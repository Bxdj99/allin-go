package provider

import (
	"strings"
	"testing"

	"allin/internal/config"
)

// TestBuildRequestCopilotStripsV1 锁住 2026-12-02 修掉的一个真实故障：
//
// 面板预设把 GitHub Copilot 的 baseUrl 写成 https://api.githubcopilot.com/v1，
// 拼上 apiPath 就是 /v1/chat/completions，上游回 404 page not found。
// 实测同一 token 直连 /chat/completions 是 200，纯粹是路径多了一层。
//
// 所以 BuildRequest 必须把末尾的 /v1 剥掉，用户面板里怎么写都能通。
func TestBuildRequestCopilotStripsV1(t *testing.T) {
	cases := []struct {
		base string
		want string
	}{
		{"https://api.githubcopilot.com/v1", "https://api.githubcopilot.com/chat/completions"},
		{"https://api.githubcopilot.com/v1/", "https://api.githubcopilot.com/chat/completions"},
		{"https://api.githubcopilot.com", "https://api.githubcopilot.com/chat/completions"},
		{"https://api.githubcopilot.com/", "https://api.githubcopilot.com/chat/completions"},
	}
	acct := &config.Account{Access: "tok"}
	for _, c := range cases {
		req, err := BuildRequest(KindCopilot, c.base, "/chat/completions", "tok", acct, []byte(`{"model":"gpt-5"}`), nil)
		if err != nil {
			t.Fatalf("base=%q 构造失败: %v", c.base, err)
		}
		if got := req.URL.String(); got != c.want {
			t.Errorf("base=%q 得到 %q，期望 %q", c.base, got, c.want)
		}
	}
}

// TestBuildRequestCopilotKeepsCustomPath 防止上面的修复过度剥离：
// 自建反代（带自己的路径前缀）不能被削成根域。
func TestBuildRequestCopilotKeepsCustomPath(t *testing.T) {
	acct := &config.Account{Access: "tok"}
	req, err := BuildRequest(KindCopilot, "https://proxy.example.com/copilot/v1", "/chat/completions", "tok", acct, []byte(`{}`), nil)
	if err != nil {
		t.Fatalf("构造失败: %v", err)
	}
	got := req.URL.String()
	if !strings.HasPrefix(got, "https://proxy.example.com/copilot/") {
		t.Fatalf("自建前缀被削掉了: %q", got)
	}
}
