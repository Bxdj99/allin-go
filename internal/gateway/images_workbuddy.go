package gateway

import (
	"bytes"
	"context"
	"encoding/json"
	"fmt"
	"io"
	"log"
	"net/http"
	"strings"
	"time"

	"allin/internal/provider/workbuddy"
)

// WorkBuddy 生图 / 改图路由。
//
// 与 Codex 生图一样走独立分流：端点、请求体、鉴权路径白名单都和 chat 不同，
// 塞进通用 forward 会被改写 model、套上下文裁剪，全是错的。
//
// 端点对应关系：
//   客户端 POST /v1/images/generations  → 上游 /v2/images/generations
//   客户端 POST /v1/images/edits        → 上游 /v2/images/edits
//
// 模型归属决定用哪家供应商：
//   hunyuan-image-alpha / -edit → workbuddy（国区）
//   hy-image-3.5                → workbuddy-ai（国际版）

// handleImagesWorkBuddy 处理 WorkBuddy 的图片请求。
// 返回 handled=false 表示不归它管，调用方继续走原有转发。
func (s *Server) handleImagesWorkBuddy(w http.ResponseWriter, r *http.Request, body []byte, edit bool) bool {
	var head struct {
		Model string `json:"model"`
	}
	if json.Unmarshal(body, &head) != nil {
		return false
	}
	// 模型名可能带「供应商/模型」前缀，剥掉再判。
	bare := head.Model
	if i := strings.LastIndex(bare, "/"); i >= 0 {
		bare = bare[i+1:]
	}
	if !workbuddy.IsImageModel(bare) {
		return false
	}

	providerID := workbuddy.ImageModelProvider(bare)
	cfg := s.store.Snapshot()
	prov := cfg.FindProvider(providerID)
	if prov == nil || !prov.IsEnabled() {
		s.fail(w, http.StatusBadRequest, fmt.Sprintf(
			"生图需要 %s 供应商：请先在「供应商」里添加并登录账号", providerID))
		return true
	}

	// 与通用转发一致的 Key 准入：模型白名单、配额预留、统一用量事件。
	uc, admitted := s.admitImageUsage(w, r, prov.ID, head.Model, body)
	if !admitted {
		return true
	}
	defer uc.releaseKeyReservation()

	payload, err := workbuddy.BuildImageBody(body, bare, edit)
	if err != nil {
		uc.record(prov.ID, head.Model, false, usageTokens{})
		s.fail(w, http.StatusBadRequest, err.Error())
		return true
	}

	base := strings.TrimSpace(prov.BaseURL)
	if base == "" {
		if providerID == "workbuddy-ai" {
			base = "https://www.workbuddy.ai"
		} else {
			base = "https://copilot.tencent.com"
		}
	}
	endpoint := strings.TrimRight(base, "/") + workbuddy.ImageEndpoint(bare, edit)

	// 生图慢，给足时间（90 秒）；换号只做一轮，失败如实回报。
	ctx, cancel := context.WithTimeout(r.Context(), 90*time.Second)
	defer cancel()

	exclude := map[string]bool{}
	var lastErr string
	for attempt := 0; attempt < 2; attempt++ {
		acct := s.pool.Pick(prov, exclude)
		if acct == nil {
			break
		}
		exclude[acct.ID] = true

		raw, gerr := sendWorkBuddyImage(ctx, endpoint, acct.Key(), prov.Headers, payload, providerID)
		if gerr == nil {
			s.pool.Success(prov.ID, acct.ID)
			uc.accountID = acct.ID
			uc.status = http.StatusOK
			// 拆外壳并校验
			inner, uerr := workbuddy.UnwrapImageResponse(raw)
			if uerr != nil {
				lastErr = uerr.Error()
				continue
			}
			uc.record(prov.ID, head.Model, true, usageTokens{})
			w.Header().Set("Content-Type", "application/json")
			w.WriteHeader(http.StatusOK)
			_, _ = w.Write(inner)
			return true
		}
		lastErr = gerr.Error()
		if r.Context().Err() == context.Canceled {
			uc.clientGone = true
			uc.record(prov.ID, head.Model, false, usageTokens{})
			quality.RecordError(errClientGone)
			return true
		}
		quality.RecordError(errNetwork)
		s.pool.Fail(prov.ID, acct.ID, http.StatusBadGateway, truncate(lastErr, 160))
		log.Printf("WorkBuddy 图片请求失败（%s/%s）: %v", prov.ID, acct.ID, gerr)
	}

	if lastErr == "" {
		lastErr = "没有可用账号"
	}
	uc.record(prov.ID, head.Model, false, usageTokens{})
	s.fail(w, http.StatusBadGateway, "WorkBuddy 图片生成失败: "+lastErr)
	return true
}

// sendWorkBuddyImage 发一次图片请求。
func sendWorkBuddyImage(ctx context.Context, endpoint, token string, headers map[string]string, payload []byte, providerID string) ([]byte, error) {
	req, err := http.NewRequestWithContext(ctx, http.MethodPost, endpoint, bytes.NewReader(payload))
	if err != nil {
		return nil, err
	}
	req.Header.Set("Content-Type", "application/json")
	req.Header.Set("Accept", "application/json")
	req.Header.Set("Authorization", "Bearer "+token)
	for k, v := range headers {
		req.Header.Set(k, v)
	}
	// 图片路由的 X-Domain 兜底：上游缺这个头会拒。
	if req.Header.Get("X-Domain") == "" {
		if providerID == "workbuddy-ai" {
			req.Header.Set("X-Domain", "www.workbuddy.ai")
		} else {
			req.Header.Set("X-Domain", "copilot.tencent.com")
		}
	}

	client := &http.Client{Timeout: 90 * time.Second}
	resp, err := client.Do(req)
	if err != nil {
		return nil, err
	}
	defer resp.Body.Close()
	raw, err := io.ReadAll(io.LimitReader(resp.Body, 16<<20))
	if err != nil {
		return nil, err
	}
	if resp.StatusCode < 200 || resp.StatusCode >= 300 {
		return nil, fmt.Errorf("上游 HTTP %d: %s", resp.StatusCode, truncate(string(raw), 300))
	}
	return raw, nil
}
