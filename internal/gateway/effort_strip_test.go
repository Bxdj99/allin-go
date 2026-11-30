package gateway

import (
	"encoding/json"
	"testing"
)

// TestStripEffort 锁住「降级换模型清掉思考档位」的行为：
// 上游对不支持的 reasoning_effort 直接报 11150，
// the reasoning effort value is not supported by the current model，
// 换模型时必须清掉，让新模型按自己的默认档位走。
func TestStripEffort(t *testing.T) {
	cases := []struct {
		name string
		in   string
	}{
		{
			name: "顶层 reasoning_effort 被删",
			in:   `{"model":"glm-5.0-turbo","reasoning_effort":"high","messages":[]}`,
		},
		{
			name: "reasoning.effort 被删，其它字段保留",
			in:   `{"model":"x","reasoning":{"effort":"max","summary":"auto"},"messages":[]}`,
		},
		{
			name: "reasoning 只有 effort 时整体删除",
			in:   `{"model":"x","reasoning":{"effort":"high"},"messages":[]}`,
		},
		{
			name: "没有档位时原样返回",
			in:   `{"model":"x","messages":[]}`,
		},
	}
	for _, c := range cases {
		t.Run(c.name, func(t *testing.T) {
			got, err := stripEffort([]byte(c.in))
			if err != nil {
				t.Fatalf("stripEffort 报错: %v", err)
			}
			var m map[string]json.RawMessage
			if err := json.Unmarshal(got, &m); err != nil {
				t.Fatalf("结果不是合法 JSON: %v", err)
			}
			if _, ok := m["reasoning_effort"]; ok {
				t.Fatalf("reasoning_effort 没有被删: %s", got)
			}
			if raw, ok := m["reasoning"]; ok {
				var r map[string]json.RawMessage
				if err := json.Unmarshal(raw, &r); err != nil {
					t.Fatalf("reasoning 不是合法 JSON: %v", err)
				}
				if _, has := r["effort"]; has {
					t.Fatalf("reasoning.effort 没有被删: %s", got)
				}
				if len(r) == 0 {
					t.Fatalf("reasoning 应整体删除而不是留空对象: %s", got)
				}
			}
		})
	}
}

func TestStripEffortKeepsSummary(t *testing.T) {
	in := []byte(`{"model":"x","reasoning":{"effort":"high","summary":"auto"}}`)
	got, err := stripEffort(in)
	if err != nil {
		t.Fatal(err)
	}
	var m map[string]json.RawMessage
	if err := json.Unmarshal(got, &m); err != nil {
		t.Fatal(err)
	}
	var r map[string]json.RawMessage
	if err := json.Unmarshal(m["reasoning"], &r); err != nil {
		t.Fatalf("reasoning 应保留: %v", err)
	}
	if string(r["summary"]) != `"auto"` {
		t.Fatalf("summary 应保留，实际: %s", got)
	}
}

func TestStripEffortNoop(t *testing.T) {
	in := []byte(`{"model":"x","messages":[]}`)
	got, err := stripEffort(in)
	if err != nil {
		t.Fatal(err)
	}
	if string(got) != string(in) {
		t.Fatalf("无档位时应原样返回，实际: %s", got)
	}
}

func TestStripEffortInvalidJSON(t *testing.T) {
	if _, err := stripEffort([]byte(`{not json}`)); err == nil {
		t.Fatal("非法 JSON 应报错")
	}
}
