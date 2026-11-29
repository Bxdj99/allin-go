package raccoon

import (
	"encoding/json"
	"strings"
	"testing"
)

// 登录状态：401 是 expired。
func TestSignInState(t *testing.T) {
	if got := SignInState(401, false, false); got != "expired" {
		t.Errorf("401 应为 expired，实际 %q", got)
	}
	if got := SignInState(200, true, true); got != "renewed" {
		t.Errorf("续期成功应为 renewed，实际 %q", got)
	}
	if got := SignInState(200, false, true); got != "kept" {
		t.Errorf("普通成功应为 kept，实际 %q", got)
	}
	if got := SignInState(500, false, false); got != "kept" {
		t.Errorf("非 401 失败应为 kept，实际 %q", got)
	}
	// 401 优先于 renewed
	if got := SignInState(401, true, false); got != "expired" {
		t.Errorf("401 应优先判 expired，实际 %q", got)
	}
}

// 有 model 键的 JSON 要被改写。
func TestRewriteJSON(t *testing.T) {
	in := `{"id":"x","model":"internal-name","choices":[]}`
	out := RewriteJSON(in, "client-model")
	if !strings.Contains(out, `"client-model"`) {
		t.Errorf("model 应被改写，实际 %q", out)
	}
	if !strings.Contains(out, `"choices"`) {
		t.Errorf("其它字段应保留，实际 %q", out)
	}
}

// 没有 model 键时原样返回。
func TestRewriteJSONNoModelKey(t *testing.T) {
	in := `{"id":"x","choices":[]}`
	if got := RewriteJSON(in, "client-model"); got != in {
		t.Errorf("无 model 键应原样返回，实际 %q", got)
	}
}

// 非 JSON 原样返回。
func TestRewriteJSONNotJSON(t *testing.T) {
	in := "plain text"
	if got := RewriteJSON(in, "m"); got != in {
		t.Errorf("非 JSON 应原样返回，实际 %q", got)
	}
}

// 没指定模型名时原样返回。
func TestRewriteJSONEmptyModel(t *testing.T) {
	in := `{"model":"x"}`
	if got := RewriteJSON(in, ""); got != in {
		t.Errorf("没指定模型名应原样返回，实际 %q", got)
	}
}

// 其它字段必须一个字节不动。
func TestRewriteJSONPreservesOtherFields(t *testing.T) {
	in := `{"id":"abc","model":"internal","created":123,"usage":{"in":10,"out":20}}`
	out := RewriteJSON(in, "mine")
	var a, b map[string]any
	if err := json.Unmarshal([]byte(in), &a); err != nil {
		t.Fatal(err)
	}
	if err := json.Unmarshal([]byte(out), &b); err != nil {
		t.Fatalf("输出不是合法 JSON: %q", out)
	}
	if a["id"] != b["id"] || a["created"] != b["created"] {
		t.Error("其它字段不该变")
	}
	if b["model"] != "mine" {
		t.Errorf("model 应改，实际 %v", b["model"])
	}
}

// SSE：data 行的 model 要改写。
func TestRewriteSSELine(t *testing.T) {
	in := `data: {"id":"x","model":"internal","choices":[]}`
	out := RewriteSSELine(in, "client-model")
	if !strings.Contains(out, `"client-model"`) {
		t.Errorf("应改写 model，实际 %q", out)
	}
	if !strings.HasPrefix(out, "data: ") {
		t.Errorf("应保留 data: 前缀，实际 %q", out)
	}
}

// SSE：非 data 行原样返回。
func TestRewriteSSELineNonData(t *testing.T) {
	for _, line := range []string{"", ": heartbeat", "event: message", "id: 1"} {
		if got := RewriteSSELine(line, "m"); got != line {
			t.Errorf("%q 不该改，实际 %q", line, got)
		}
	}
}

// SSE：[DONE] 原样返回。
func TestRewriteSSELineDone(t *testing.T) {
	in := "data: [DONE]"
	if got := RewriteSSELine(in, "m"); got != in {
		t.Errorf("[DONE] 不该改，实际 %q", got)
	}
}

// SSE：空载荷原样返回。
func TestRewriteSSELineEmptyData(t *testing.T) {
	in := "data: "
	if got := RewriteSSELine(in, "m"); got != in {
		t.Errorf("空载荷不该改，实际 %q", got)
	}
}

// SSE：解析不了的行原样透传（不能丢）。
func TestRewriteSSELineUnparsable(t *testing.T) {
	in := "data: {not valid json"
	if got := RewriteSSELine(in, "m"); got != in {
		t.Errorf("解析不了应原样返回，实际 %q", got)
	}
}

// SSE：model 已一致时不重复改写。
func TestRewriteSSELineAlreadyMatch(t *testing.T) {
	in := `data: {"model":"client-model"}`
	if got := RewriteSSELine(in, "client-model"); got != in {
		t.Errorf("已一致不该改，实际 %q", got)
	}
}

// SSE：没有 model 键原样返回。
func TestRewriteSSELineNoModel(t *testing.T) {
	in := `data: {"choices":[]}`
	if got := RewriteSSELine(in, "m"); got != in {
		t.Errorf("无 model 键不该改，实际 %q", got)
	}
}

// RewriteJSONChanged 判断是否改动。
func TestRewriteJSONChanged(t *testing.T) {
	if RewriteJSONChanged(`{"model":"a"}`, `{"model":"b"}`) != true {
		t.Error("不同应返回 true")
	}
	if RewriteJSONChanged(`{"model":"a"}`, `{"model":"a"}`) != false {
		t.Error("相同应返回 false")
	}
}
