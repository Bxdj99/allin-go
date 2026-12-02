package gateway

import (
	"encoding/json"
	"io"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"strings"
	"testing"

	"allin/internal/config"
)

// 端到端：起一个假的 WorkBuddy 上游，复刻「按 role 判第三方客户端」的指纹逻辑，
// 走完整的 /v1/chat/completions 链路，验证：
//
//	开关关闭 → 上游看到 system → 400（行为不变，老用户不受影响）
//	开关开启 → 上游看到 user   → 200
//
// 这个测试的价值在于「验证真的改到了发往上游的报文」，而不是只测 FoldOpenAI
// 这个纯函数。fold 的接线位置一旦放错（比如放在 scrub 之前、或者被后面的
// 注入又塞回一条 system），单测全绿但线上照样 400。

// fakeWorkBuddyUpstream 复刻上游的指纹判定：
// 只要 messages[] 里出现 system / developer / assistant 角色，就按
// 「未批准的渠道」拒绝；只有 user 放行。
//
// 依据（2026-12-02 用户实测判定矩阵，同一账号同一模型）：
//
//	system 400 / developer 400 / assistant 400 / user 200
//
// 注意上游是流式的（WorkBuddy 只吃 stream:true），所以成功时回 SSE。
func fakeWorkBuddyUpstream(t *testing.T, seen *[]map[string]any) *httptest.Server {
	t.Helper()
	return httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		raw, _ := io.ReadAll(r.Body)
		var body map[string]any
		_ = json.Unmarshal(raw, &body)

		var roles []string
		if msgs, ok := body["messages"].([]any); ok {
			for _, it := range msgs {
				m, _ := it.(map[string]any)
				role, _ := m["role"].(string)
				roles = append(roles, role)
			}
		}
		if seen != nil {
			*seen = append(*seen, body)
		}

		for _, role := range roles {
			if role != "user" {
				// 复刻上游原话，连 code 都对上，便于确认我们没在别处误判
				w.Header().Set("Content-Type", "application/json")
				w.WriteHeader(http.StatusBadRequest)
				_, _ = io.WriteString(w, `{"code":"11-128","msg":"Illegal API invocation from an unapproved channel","retry_policy":{"retry":false}}`)
				return
			}
		}

		w.Header().Set("Content-Type", "text/event-stream")
		w.WriteHeader(http.StatusOK)
		_, _ = io.WriteString(w, "data: {\"choices\":[{\"delta\":{\"content\":\"OK\"},\"index\":0}],\"usage\":{\"prompt_tokens\":12,\"completion_tokens\":1,\"total_tokens\":13}}\n\n")
		_, _ = io.WriteString(w, "data: [DONE]\n\n")
	}))
}

// newFoldTestServer 起一个带假 WorkBuddy 上游的网关，fold 开关由参数决定。
func newFoldTestServer(t *testing.T, fold bool) (*Server, *[]map[string]any) {
	t.Helper()
	var seen []map[string]any
	up := fakeWorkBuddyUpstream(t, &seen)
	t.Cleanup(up.Close)

	dir := t.TempDir()
	path := filepath.Join(dir, "config.json")
	foldJSON := "false"
	if fold {
		foldJSON = "true"
	}
	cfg := `{"server":{"host":"127.0.0.1","port":3425,"authKey":"k"},
	  "prompt":{"mode":"passthrough","foldSystemToUser":` + foldJSON + `},
	  "providers":[{
	    "id":"workbuddy","kind":"workbuddy","baseUrl":"` + up.URL + `",
	    "accounts":[{"id":"a1","access":"tok","uid":"u1"}],
	    "models":["deepseek-v4.1-flash"]
	  }]}`
	if err := os.WriteFile(path, []byte(cfg), 0o600); err != nil {
		t.Fatalf("写配置: %v", err)
	}
	store, err := config.NewStore(path)
	if err != nil {
		t.Fatalf("NewStore: %v", err)
	}
	return New(store), &seen
}

// postChatFold 发一次 chat/completions。
// 名字带 Fold 前缀：deepseek_test.go 里已有一个 postChat(t, s, key, body) (int, string)，
// 同包内不能重名（v1.37 上游移植轮踩过「新函数与包内已有函数撞车」）。
func postChatFold(t *testing.T, srv *Server, body string) *httptest.ResponseRecorder {
	t.Helper()
	req := httptest.NewRequest(http.MethodPost, "/v1/chat/completions", strings.NewReader(body))
	req.Header.Set("Authorization", "Bearer k")
	req.Header.Set("Content-Type", "application/json")
	rec := httptest.NewRecorder()
	srv.ServeHTTP(rec, req)
	return rec
}

// 报告第 2 节的 A 请求：开关关闭时行为不变 —— 上游收到的仍是 system 角色，请求仍然失败。
//
// 这里断言的是「上游看到的 role 没被改写」，而不是「客户端拿到 400」。
// 原因是网关本来就有一条被动的拒答改写（refusal.go：补逗号 / system 合并进 user），
// 它会在这个 400 上再打一次上游，最终可能以 502 收场。
// 那条被动路径是既有行为，本次不改；这里只保证「默认关掉折叠时不会主动改写角色」。
func TestFoldOffSystemStillRejected(t *testing.T) {
	srv, seen := newFoldTestServer(t, false)
	rec := postChatFold(t, srv, `{"model":"workbuddy/deepseek-v4.1-flash","stream":true,
	  "messages":[{"role":"system","content":"You are an AI agent powered by DeepSeek Harness."}],
	  "max_tokens":2}`)
	if rec.Code == http.StatusOK {
		t.Fatalf("开关关闭时不该成功（说明折叠被误触发）：%s", rec.Body.String())
	}
	if len(*seen) == 0 {
		t.Fatal("上游没收到请求")
	}
	// 第一次发给上游的报文里必须还是 system
	first := (*seen)[0]
	msgs, _ := first["messages"].([]any)
	if len(msgs) == 0 {
		t.Fatal("上游收到的 messages 为空")
	}
	m, _ := msgs[0].(map[string]any)
	if role, _ := m["role"].(string); role != "system" {
		t.Fatalf("开关关闭时上游收到 role = %q，应为 system（折叠不该生效）", role)
	}
}

// 报告第 2 节的 A 请求：开关开启后必须变成 200。
func TestFoldOnSystemPasses(t *testing.T) {
	srv, seen := newFoldTestServer(t, true)
	rec := postChatFold(t, srv, `{"model":"workbuddy/deepseek-v4.1-flash","stream":true,
	  "messages":[{"role":"system","content":"You are an AI agent powered by DeepSeek Harness."}],
	  "max_tokens":2}`)
	if rec.Code != http.StatusOK {
		t.Fatalf("开关开启后 system 应 200，实际 %d：%s", rec.Code, rec.Body.String())
	}
	// 确认上游真的收到了 user，而不是我们本地伪造了 200
	if len(*seen) == 0 {
		t.Fatal("上游没收到请求")
	}
	got := (*seen)[len(*seen)-1]
	msgs, _ := got["messages"].([]any)
	if len(msgs) == 0 {
		t.Fatal("上游收到的 messages 为空")
	}
	m, _ := msgs[0].(map[string]any)
	if role, _ := m["role"].(string); role != "user" {
		t.Fatalf("上游收到的 role = %q，应为 user", role)
	}
	// 内容必须一字不动（默认 tag 开着，所以只检查原句还在里面）
	content, _ := m["content"].(string)
	if !strings.Contains(content, "You are an AI agent powered by DeepSeek Harness.") {
		t.Fatalf("内容被改了: %q", content)
	}
}

// 报告第 2 节的 B 请求：user 本来就该 200，开关开不开都一样。
func TestFoldUserUnaffected(t *testing.T) {
	for _, fold := range []bool{false, true} {
		srv, _ := newFoldTestServer(t, fold)
		rec := postChatFold(t, srv, `{"model":"workbuddy/deepseek-v4.1-flash","stream":true,
		  "messages":[{"role":"user","content":"You are an AI agent powered by DeepSeek Harness."}],
		  "max_tokens":2}`)
		if rec.Code != http.StatusOK {
			t.Fatalf("fold=%v 时 user 请求应 200，实际 %d：%s", fold, rec.Code, rec.Body.String())
		}
	}
}

// 报告第 3 节的真实形态：首条 role=developer + 64 个 tools + stream。
// 这是现有 refusal.go 完全漏掉的场景（它只认 system）。
func TestFoldRealRequestWithDeveloperAndTools(t *testing.T) {
	srv, seen := newFoldTestServer(t, true)
	tools := make([]string, 0, 64)
	for i := 0; i < 64; i++ {
		tools = append(tools, `{"type":"function","function":{"name":"tool_`+
			string(rune('a'+i%26))+`_`+string(rune('0'+i/26))+`","parameters":{"type":"object","properties":{}}}}`)
	}
	body := `{"model":"workbuddy/deepseek-v4.1-flash","stream":true,"tools":[` + strings.Join(tools, ",") + `],
	  "messages":[{"role":"developer","content":"` + strings.Repeat("系统提示词", 100) + `"},
	              {"role":"user","content":"hi"}]}`
	rec := postChatFold(t, srv, body)
	if rec.Code != http.StatusOK {
		t.Fatalf("developer + 64 tools 应 200，实际 %d：%s", rec.Code, rec.Body.String())
	}
	got := (*seen)[len(*seen)-1]
	// tools 必须原样保留（改写会打乱前缀缓存）
	gotTools, _ := got["tools"].([]any)
	if len(gotTools) != 64 {
		t.Fatalf("上游收到的 tools 数量 = %d，应为 64", len(gotTools))
	}
	msgs, _ := got["messages"].([]any)
	if len(msgs) != 2 {
		t.Fatalf("messages 数量 = %d，应为 2", len(msgs))
	}
	first, _ := msgs[0].(map[string]any)
	if role, _ := first["role"].(string); role != "user" {
		t.Fatalf("首条 role = %q，应为 user", role)
	}
	second, _ := msgs[1].(map[string]any)
	if role, _ := second["role"].(string); role != "user" {
		t.Fatalf("第二条 role = %q，应为 user", role)
	}
}

// 折叠必须发生在「注入自己的提示词之后」：否则注入新塞的那条 system 又会被上游拒。
// 这条测试用 inject 模式跑一遍，锁住接线顺序。
func TestFoldRunsAfterInject(t *testing.T) {
	var seen []map[string]any
	up := fakeWorkBuddyUpstream(t, &seen)
	t.Cleanup(up.Close)

	dir := t.TempDir()
	path := filepath.Join(dir, "config.json")
	cfg := `{"server":{"host":"127.0.0.1","port":3425,"authKey":"k"},
	  "prompt":{"mode":"inject","inline":"你是 M0SS。","foldSystemToUser":true},
	  "providers":[{
	    "id":"workbuddy","kind":"workbuddy","baseUrl":"` + up.URL + `",
	    "accounts":[{"id":"a1","access":"tok","uid":"u1"}],
	    "models":["deepseek-v4.1-flash"]
	  }]}`
	if err := os.WriteFile(path, []byte(cfg), 0o600); err != nil {
		t.Fatalf("写配置: %v", err)
	}
	store, err := config.NewStore(path)
	if err != nil {
		t.Fatalf("NewStore: %v", err)
	}
	srv := New(store)

	rec := postChatFold(t, srv, `{"model":"workbuddy/deepseek-v4.1-flash","stream":true,
	  "messages":[{"role":"user","content":"hi"}]}`)
	if rec.Code != http.StatusOK {
		t.Fatalf("inject + fold 应 200，实际 %d：%s（说明折叠放在了注入之前）", rec.Code, rec.Body.String())
	}
	// 注入的那条 system 也必须被折成 user
	got := seen[len(seen)-1]
	msgs, _ := got["messages"].([]any)
	if len(msgs) == 0 {
		t.Fatal("上游收到的 messages 为空")
	}
	for i, it := range msgs {
		m, _ := it.(map[string]any)
		if role, _ := m["role"].(string); role == "system" || role == "developer" {
			t.Fatalf("第 %d 条仍是 %q —— 折叠没跑在注入之后", i, role)
		}
	}
	// 注入的正文必须在（折叠只改 role，不改内容）
	found := false
	for _, it := range msgs {
		m, _ := it.(map[string]any)
		if c, _ := m["content"].(string); strings.Contains(c, "你是 M0SS") {
			found = true
		}
	}
	if !found {
		t.Fatal("注入的提示词正文丢了 —— 折叠不该删内容")
	}
}

// 折叠开关必须能通过 /api/prompt 保存并读回（面板要能改）。
func TestFoldSwitchPersistsViaAPI(t *testing.T) {
	srv, _ := newFoldTestServer(t, false)

	req := httptest.NewRequest(http.MethodPost, "/api/prompt",
		strings.NewReader(`{"foldSystemToUser":true}`))
	req.Header.Set("Authorization", "Bearer k")
	req.Header.Set("Content-Type", "application/json")
	rec := httptest.NewRecorder()
	srv.ServeHTTP(rec, req)
	if rec.Code != http.StatusOK {
		t.Fatalf("保存失败 %d：%s", rec.Code, rec.Body.String())
	}
	if !strings.Contains(rec.Body.String(), `"foldSystemToUser":true`) {
		t.Fatalf("返回里没有 foldSystemToUser=true：%s", rec.Body.String())
	}

	// 读回
	req = httptest.NewRequest(http.MethodGet, "/api/prompt", nil)
	req.Header.Set("Authorization", "Bearer k")
	rec = httptest.NewRecorder()
	srv.ServeHTTP(rec, req)
	if !strings.Contains(rec.Body.String(), `"foldSystemToUser":true`) {
		t.Fatalf("读回时开关丢了：%s", rec.Body.String())
	}
}

// 只改 mode（不带 fold 字段）时，折叠开关不能被重置 —— 这是面板最可能的误操作路径。
func TestFoldSwitchSurvivesModeOnlySave(t *testing.T) {
	srv, _ := newFoldTestServer(t, true)

	req := httptest.NewRequest(http.MethodPost, "/api/prompt",
		strings.NewReader(`{"mode":"inject","inline":"人设"}`))
	req.Header.Set("Authorization", "Bearer k")
	req.Header.Set("Content-Type", "application/json")
	rec := httptest.NewRecorder()
	srv.ServeHTTP(rec, req)
	if rec.Code != http.StatusOK {
		t.Fatalf("保存失败 %d：%s", rec.Code, rec.Body.String())
	}
	if !strings.Contains(rec.Body.String(), `"foldSystemToUser":true`) {
		t.Fatalf("只改 mode 把折叠开关冲掉了：%s", rec.Body.String())
	}
}
