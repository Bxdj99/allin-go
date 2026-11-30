package workbuddy

import (
	"encoding/json"
	"strings"
	"testing"
)

// buildBigBody 造一个指定体积的请求体（中文，1 字≈1 token）。
func buildBigBody(tokens int) []byte {
	msg := strings.Repeat("中", tokens)
	body := map[string]any{
		"messages": []any{
			map[string]any{"role": "user", "content": msg},
		},
	}
	b, _ := json.Marshal(body)
	return b
}

// 关键回归：预算调高必须真的生效（之前只能调低）。
func TestTrimBudgetCanRaise(t *testing.T) {
	body := buildBigBody(1_200_000) // 超过任何上限

	// 默认预算
	def, err := TrimContextTo(body, 0)
	if err != nil {
		t.Fatalf("默认裁剪失败: %v", err)
	}
	if def.Estimated > maxPromptTokens {
		t.Errorf("默认应裁到 %d 以内，实际 %d", maxPromptTokens, def.Estimated)
	}

	// 调到 100 万：必须比默认保留更多
	big, err := TrimContextTo(body, 1_000_000)
	if err != nil {
		t.Fatalf("大预算裁剪失败: %v", err)
	}
	if big.Estimated <= def.Estimated {
		t.Errorf("预算 100 万应比默认保留更多：%d vs %d", big.Estimated, def.Estimated)
	}
}

// 关键回归：预算再高也不能超过上游硬上限。
func TestTrimBudgetClampedToCeiling(t *testing.T) {
	body := buildBigBody(3_000_000)
	res, err := TrimContextTo(body, 5_000_000) // 故意给个离谱的值
	if err != nil {
		t.Fatalf("裁剪失败: %v", err)
	}
	if res.Estimated > hardPromptCeiling {
		t.Errorf("必须夹到 %d，实际 %d", hardPromptCeiling, res.Estimated)
	}
}

// 预算调低仍然生效。
func TestTrimBudgetCanLower(t *testing.T) {
	body := buildBigBody(800_000)
	res, err := TrimContextTo(body, 200_000)
	if err != nil {
		t.Fatalf("裁剪失败: %v", err)
	}
	if res.Estimated > 200_000 {
		t.Errorf("小预算应裁到 20 万以内，实际 %d", res.Estimated)
	}
	if !res.Trimmed {
		t.Error("应该发生裁剪")
	}
}

// 不超预算时不动。
func TestTrimNoop(t *testing.T) {
	body := buildBigBody(1000)
	res, err := TrimContextTo(body, 0)
	if err != nil {
		t.Fatalf("失败: %v", err)
	}
	if res.Trimmed {
		t.Errorf("小请求不该裁剪，实际丢掉 %d 条", res.Dropped)
	}
}
