package gateway

import (
	"encoding/json"
	"testing"

	"allin/internal/config"
)

func TestResolveEffortOutputConfig(t *testing.T) {
	var body map[string]json.RawMessage
	_ = json.Unmarshal([]byte(`{"thinking":{"type":"adaptive","display":"updates"},"output_config":{"effort":"max"}}`), &body)
	if got := resolveEffort(&config.Config{}, "", body); got != "max" {
		t.Fatalf("output_config.effort=max 应解析为 max，实际 %q", got)
	}
}

func TestResolveEffortAdaptiveThinking(t *testing.T) {
	var body map[string]json.RawMessage
	_ = json.Unmarshal([]byte(`{"thinking":{"type":"adaptive"}}`), &body)
	if got := resolveEffort(&config.Config{}, "", body); got != "high" {
		t.Fatalf("adaptive 无显式 effort 时应按 high 处理，实际 %q", got)
	}
}

func TestResolveEffortBudget(t *testing.T) {
	var body map[string]json.RawMessage
	_ = json.Unmarshal([]byte(`{"thinking":{"type":"enabled","budget_tokens":60000}}`), &body)
	if got := resolveEffort(&config.Config{}, "", body); got != "max" {
		t.Fatalf("60000 预算应折算成 max，实际 %q", got)
	}
}
