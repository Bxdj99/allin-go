package raccoon

import (
	"encoding/json"
	"testing"
)

// 造一份带档位声明的模型目录
func testCatalog() map[string]any {
	return map[string]any{
		"glm-x": map[string]any{
			"name": "glm-x",
			"params": map[string]any{
				"raccoon_thinking": map[string]any{
					"display_levels": []any{
						map[string]any{"value": "level_1"},
						map[string]any{"value": "level_3"},
						map[string]any{"value": "level_5"},
					},
				},
			},
		},
	}
}

func TestApplyThinkingMapsHigh(t *testing.T) {
	body := []byte(`{"model":"glm-x","reasoning_effort":"high","messages":[]}`)
	out, changed := ApplyThinking(body, testCatalog(), "glm-x")
	if !changed {
		t.Fatal("high 应当被映射")
	}
	var m map[string]any
	json.Unmarshal(out, &m)
	if _, ok := m["reasoning_effort"]; ok {
		t.Error("reasoning_effort 应被删掉（上游不认）")
	}
	// high=4，目录只有 1/3/5 → 向上取 5
	if m["raccoon_thinking_level"] != "level_5" {
		t.Errorf("high 应映射到 level_5，实际 %v", m["raccoon_thinking_level"])
	}
}

func TestApplyThinkingMinimalCeiling(t *testing.T) {
	body := []byte(`{"model":"glm-x","reasoning_effort":"minimal","messages":[]}`)
	out, _ := ApplyThinking(body, testCatalog(), "glm-x")
	var m map[string]any
	json.Unmarshal(out, &m)
	// minimal=1，目录有 1 → 取 1
	if m["raccoon_thinking_level"] != "level_1" {
		t.Errorf("minimal 应映射到 level_1，实际 %v", m["raccoon_thinking_level"])
	}
}

func TestApplyThinkingLowCeiling(t *testing.T) {
	body := []byte(`{"model":"glm-x","reasoning_effort":"low","messages":[]}`)
	out, _ := ApplyThinking(body, testCatalog(), "glm-x")
	var m map[string]any
	json.Unmarshal(out, &m)
	// low=2，目录 1/3/5 → 向上取 3
	if m["raccoon_thinking_level"] != "level_3" {
		t.Errorf("low 应映射到 level_3，实际 %v", m["raccoon_thinking_level"])
	}
}

func TestApplyThinkingOff(t *testing.T) {
	body := []byte(`{"model":"glm-x","reasoning_effort":"none","messages":[]}`)
	out, changed := ApplyThinking(body, testCatalog(), "glm-x")
	if !changed {
		t.Fatal("none 也要动请求体（删掉 reasoning_effort）")
	}
	var m map[string]any
	json.Unmarshal(out, &m)
	if _, ok := m["reasoning_effort"]; ok {
		t.Error("reasoning_effort 应被删掉")
	}
	if _, ok := m["raccoon_thinking_level"]; ok {
		t.Error("none 时不该写 raccoon_thinking_level")
	}
}

// 目录没有档位声明：完全不动请求体（瞎写档位上游会报错）
func TestApplyThinkingNoCatalogLevels(t *testing.T) {
	body := []byte(`{"model":"glm-y","reasoning_effort":"high","messages":[]}`)
	out, changed := ApplyThinking(body, testCatalog(), "glm-y")
	if changed {
		t.Error("目录没有该模型档位时不该改动请求体")
	}
	if string(out) != string(body) {
		t.Error("请求体应原样返回")
	}
}

// 请求里没有 reasoning_effort 时不该无中生有
func TestApplyThinkingNoEffort(t *testing.T) {
	body := []byte(`{"model":"glm-x","messages":[]}`)
	_, changed := ApplyThinking(body, testCatalog(), "glm-x")
	if changed {
		t.Error("没有 reasoning_effort 时不该改动")
	}
}

// -p 后缀兼容
func TestApplyThinkingSuffixModel(t *testing.T) {
	body := []byte(`{"model":"glm-x-p","reasoning_effort":"high","messages":[]}`)
	out, changed := ApplyThinking(body, testCatalog(), "glm-x-p")
	if !changed {
		t.Fatal("-p 后缀应能匹配到 glm-x 的目录项")
	}
	var m map[string]any
	json.Unmarshal(out, &m)
	if m["raccoon_thinking_level"] != "level_5" {
		t.Errorf("实际 %v", m["raccoon_thinking_level"])
	}
}

// CatalogMeta 解析原始目录响应
func TestCatalogMeta(t *testing.T) {
	raw := []byte(`{"data":{"categories":[{"models":[
		{"name":"glm-x","params":{"raccoon_thinking":{"display_levels":[{"value":"level_3"}]}}}
	]}]}}`)
	meta := CatalogMeta(raw)
	if meta == nil {
		t.Fatal("应解析出元数据")
	}
	if _, ok := meta["glm-x"]; !ok {
		t.Errorf("缺少 glm-x，实际 keys=%v", meta)
	}
	// 用它做映射应能生效
	body := []byte(`{"reasoning_effort":"medium","messages":[]}`)
	out, changed := ApplyThinking(body, meta, "glm-x")
	if !changed {
		t.Fatal("从 CatalogMeta 得到的元数据应能驱动映射")
	}
	var m map[string]any
	json.Unmarshal(out, &m)
	if m["raccoon_thinking_level"] != "level_3" {
		t.Errorf("实际 %v", m["raccoon_thinking_level"])
	}
}
