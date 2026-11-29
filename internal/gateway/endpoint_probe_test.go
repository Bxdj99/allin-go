package gateway

import (
	"context"
	"testing"
)

// 支持的供应商清单要覆盖上游的全部条目。
func TestProbeSupportedProviders(t *testing.T) {
	list := SupportedProbeProviders()
	if len(list) < 15 {
		t.Errorf("应支持至少 15 家，实际 %d", len(list))
	}
	for _, must := range []string{
		"workbuddy", "raccoon", "trae-cn", "zcode", "qoder_cn",
		"cline", "codex", "github-copilot", "minimax-code",
		"loomy", "deepseek", "openai", "anthropic", "openrouter",
	} {
		if !SupportsEndpointProbe(must) {
			t.Errorf("%s 应支持探测", must)
		}
	}
	if SupportsEndpointProbe("nonexistent") {
		t.Error("不存在的供应商不该声称支持")
	}
}

// 不支持的供应商要返回明确错误。
func TestProbeUnsupported(t *testing.T) {
	res := ProbeProvider(context.Background(), "nonexistent")
	if res.OK {
		t.Error("不支持的供应商不该返回 ok")
	}
	if res.Verdict != "unsupported" {
		t.Errorf("verdict 应为 unsupported，实际 %q", res.Verdict)
	}
}

// 端点清单不能为空，且字段完整。
func TestProbeCatalogIntegrity(t *testing.T) {
	for pid, eps := range probeCatalog {
		if len(eps) == 0 {
			t.Errorf("%s 的端点清单为空", pid)
			continue
		}
		for _, ep := range eps {
			if ep.URL == "" {
				t.Errorf("%s 有端点为空的 URL", pid)
			}
			if ep.Method != "GET" && ep.Method != "OPTIONS" {
				t.Errorf("%s 端点 %s 的方法非法: %s", pid, ep.URL, ep.Method)
			}
			if ep.Role == "" || ep.Label == "" {
				t.Errorf("%s 端点 %s 缺少 role/label", pid, ep.URL)
			}
			// 必须是 https
			if len(ep.URL) < 8 || ep.URL[:8] != "https://" {
				t.Errorf("%s 端点 %s 不是 https", pid, ep.URL)
			}
		}
	}
}

// 真实探测：workbuddy 的端点应该能收到响应。
//
// 这个测试依赖网络，失败时只记日志不判失败 ——
// 因为 CI 环境可能没网，但本地跑能验证逻辑通。
func TestProbeRealWorkBuddy(t *testing.T) {
	res := ProbeProvider(context.Background(), "workbuddy")
	if !res.OK {
		t.Fatalf("探测应成功返回，实际 verdict=%s summary=%s", res.Verdict, res.Summary)
	}
	if len(res.Results) != 3 {
		t.Errorf("workbuddy 应有 3 个端点，实际 %d", len(res.Results))
	}
	t.Logf("verdict=%s summary=%s", res.Verdict, res.Summary)
	for _, r := range res.Results {
		t.Logf("  %s %s -> reachable=%v status=%d elapsed=%dms %s",
			r.Role, r.URL, r.Reachable, r.Status, r.ElapsedMS, r.Message)
	}
	// scope 说明必须存在（告诉用户这不代表自定义地址可用）
	if res.ScopeNote == "" {
		t.Error("scopeNote 不该为空")
	}
}

// 探测绝不能带认证头 —— 这个通过检查代码结构保证，测试只验证清单里没有凭据字段。
func TestProbeNoCredentials(t *testing.T) {
	for pid, eps := range probeCatalog {
		for _, ep := range eps {
			// URL 里不该出现 token/key 之类的查询参数
			for _, bad := range []string{"token=", "key=", "access_token=", "api_key="} {
				if containsSub(ep.URL, bad) {
					t.Errorf("%s 端点 %s 含凭据参数 %s", pid, ep.URL, bad)
				}
			}
		}
	}
}

// containsSub 判断子串。
func containsSub(s, sub string) bool {
	for i := 0; i+len(sub) <= len(s); i++ {
		if s[i:i+len(sub)] == sub {
			return true
		}
	}
	return false
}
