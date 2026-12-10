package gateway

import (
	"log"
	"net/http"
)

// admitImageUsage 对生图/改图入口执行与通用转发一致的 Key 准入。
//
// 2026-12-10 修：专用生图分支在 forward 的完整准入之前就 return，
// 只经过 withAuth 的停用/到期/IP 检查，模型白名单、配额和统一用量事件都没接。
// 这里补齐三件事，并返回一个 usageCtx 供调用方在结束时记账。
//
// 调用方必须 defer uc.releaseKeyReservation()，并在最终结果上调用
// uc.record(providerID, model, ok, usageTokens{})。
func (s *Server) admitImageUsage(w http.ResponseWriter, r *http.Request, providerID, model string, body []byte) (*usageCtx, bool) {
	uc := newUsageCtx(providerID + "/" + model)
	k := apiKeyFromContext(r.Context())
	if k == nil {
		return uc, true
	}
	if err := checkKeyAccess(k, clientIP(r), model); err != nil {
		log.Printf("[KEY] 图片请求拒绝 %s model=%q: %s", k.ID, model, err.Error())
		s.fail(w, keyErrStatus(err), err.Error())
		return nil, false
	}
	// 图片没有可靠的 token 用量，按请求体大小估算预留；
	// 结算时按同一估值计入配额，未知用量不当作免费。
	est := int64(estimateTokens(string(body)))
	if est < 1 {
		est = 1
	}
	resv, err := reserveKeyUsage(k, est)
	if err != nil {
		log.Printf("[KEY] 图片请求预留失败 %s model=%q: %s", k.ID, model, err.Error())
		s.fail(w, keyErrStatus(err), err.Error())
		return nil, false
	}
	uc.keyID = k.ID
	uc.keyReservation = resv
	uc.estimatedTokens = est
	return uc, true
}
