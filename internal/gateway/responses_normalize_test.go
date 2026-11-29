package gateway

import (
	"errors"
	"testing"
)

// 合法请求要原样通过。
func TestResponsesNormalizeOK(t *testing.T) {
	req := map[string]any{
		"model":  "gpt-5",
		"input":  "hello",
		"stream": true,
	}
	out, err := NormalizeResponsesRequest(req)
	if err != nil {
		t.Fatalf("应通过: %v", err)
	}
	if out["model"] != "gpt-5" {
		t.Errorf("model 应保留，实际 %v", out["model"])
	}
}

// 未知字段要剔除（不是报错）。
func TestResponsesNormalizeDropsUnknown(t *testing.T) {
	req := map[string]any{
		"model":       "gpt-5",
		"input":       "hi",
		"unknown_xyz": "drop me",
	}
	out, err := NormalizeResponsesRequest(req)
	if err != nil {
		t.Fatalf("应通过: %v", err)
	}
	if _, has := out["unknown_xyz"]; has {
		t.Error("未知字段应被剔除")
	}
}

// 显式 null 视为未提供。
func TestResponsesNormalizeDropsNull(t *testing.T) {
	req := map[string]any{
		"model":       "gpt-5",
		"temperature": nil,
		"top_p":       nil,
		"store":       nil,
	}
	out, err := NormalizeResponsesRequest(req)
	if err != nil {
		t.Fatalf("应通过: %v", err)
	}
	for _, k := range []string{"temperature", "top_p", "store"} {
		if _, has := out[k]; has {
			t.Errorf("%s 的 null 应被剔除", k)
		}
	}
}

// background=true 明确不支持。
func TestResponsesNormalizeRejectsBackground(t *testing.T) {
	req := map[string]any{"model": "gpt-5", "background": true}
	_, err := NormalizeResponsesRequest(req)
	if !errors.Is(err, ErrResponsesRequest) {
		t.Errorf("background=true 应报错，实际 %v", err)
	}
}

// previous_response_id 非空明确不支持。
func TestResponsesNormalizeRejectsPreviousID(t *testing.T) {
	req := map[string]any{"model": "gpt-5", "previous_response_id": "resp_123"}
	_, err := NormalizeResponsesRequest(req)
	if !errors.Is(err, ErrResponsesRequest) {
		t.Errorf("应报错，实际 %v", err)
	}
	// 空串视为未提供
	req2 := map[string]any{"model": "gpt-5", "previous_response_id": ""}
	if _, err := NormalizeResponsesRequest(req2); err != nil {
		t.Errorf("空串应通过，实际 %v", err)
	}
}

// conversation / prompt 明确不支持。
func TestResponsesNormalizeRejectsConversation(t *testing.T) {
	for _, req := range []map[string]any{
		{"model": "x", "conversation": "conv_1"},
		{"model": "x", "prompt": map[string]any{"id": "p1"}},
	} {
		if _, err := NormalizeResponsesRequest(req); !errors.Is(err, ErrResponsesRequest) {
			t.Errorf("%v 应报错，实际 %v", req, err)
		}
	}
}

// top_logprobs 范围校验。
func TestResponsesNormalizeTopLogprobs(t *testing.T) {
	ok := []float64{0, 5, 20}
	for _, n := range ok {
		req := map[string]any{"model": "x", "top_logprobs": n}
		if _, err := NormalizeResponsesRequest(req); err != nil {
			t.Errorf("%v 应通过，实际 %v", n, err)
		}
	}
	bad := []any{float64(-1), float64(21), 1.5, "3"}
	for _, n := range bad {
		req := map[string]any{"model": "x", "top_logprobs": n}
		if _, err := NormalizeResponsesRequest(req); !errors.Is(err, ErrResponsesRequest) {
			t.Errorf("%v 应报错，实际 %v", n, err)
		}
	}
}

// prompt_cache_retention 枚举校验。
func TestResponsesNormalizeCacheRetention(t *testing.T) {
	for _, s := range []string{"in_memory", "24h"} {
		req := map[string]any{"model": "x", "prompt_cache_retention": s}
		if _, err := NormalizeResponsesRequest(req); err != nil {
			t.Errorf("%q 应通过，实际 %v", s, err)
		}
	}
	for _, s := range []string{"1h", "forever", ""} {
		req := map[string]any{"model": "x", "prompt_cache_retention": s}
		if _, err := NormalizeResponsesRequest(req); !errors.Is(err, ErrResponsesRequest) {
			t.Errorf("%q 应报错，实际 %v", s, err)
		}
	}
}

// context_management 空数组视为未提供，非空报错。
func TestResponsesNormalizeContextManagement(t *testing.T) {
	req := map[string]any{"model": "x", "context_management": []any{}}
	out, err := NormalizeResponsesRequest(req)
	if err != nil {
		t.Fatalf("空数组应通过，实际 %v", err)
	}
	if _, has := out["context_management"]; has {
		t.Error("空数组应被剔除")
	}
	req2 := map[string]any{"model": "x", "context_management": []any{"auto"}}
	if _, err := NormalizeResponsesRequest(req2); !errors.Is(err, ErrResponsesRequest) {
		t.Error("非空数组应报错")
	}
}

// text.verbosity 枚举。
func TestResponsesNormalizeVerbosity(t *testing.T) {
	for _, s := range []string{"low", "medium", "high"} {
		req := map[string]any{"model": "x", "text": map[string]any{"verbosity": s}}
		if _, err := NormalizeResponsesRequest(req); err != nil {
			t.Errorf("%q 应通过，实际 %v", s, err)
		}
	}
	req := map[string]any{"model": "x", "text": map[string]any{"verbosity": "extreme"}}
	if _, err := NormalizeResponsesRequest(req); !errors.Is(err, ErrResponsesRequest) {
		t.Error("非法 verbosity 应报错")
	}
}

// reasoning.summary 枚举。
func TestResponsesNormalizeReasoningSummary(t *testing.T) {
	for _, s := range []string{"auto", "concise", "detailed"} {
		req := map[string]any{"model": "x", "reasoning": map[string]any{"summary": s}}
		if _, err := NormalizeResponsesRequest(req); err != nil {
			t.Errorf("%q 应通过，实际 %v", s, err)
		}
	}
	req := map[string]any{"model": "x", "reasoning": map[string]any{"summary": "verbose"}}
	if _, err := NormalizeResponsesRequest(req); !errors.Is(err, ErrResponsesRequest) {
		t.Error("非法 summary 应报错")
	}
}

// stream_options 只保留认识的字段且校验类型。
func TestResponsesNormalizeStreamOptions(t *testing.T) {
	req := map[string]any{
		"model": "x",
		"stream_options": map[string]any{
			"include_usage": true,
			"extra_field":   "drop",
		},
	}
	out, err := NormalizeResponsesRequest(req)
	if err != nil {
		t.Fatalf("应通过: %v", err)
	}
	opts := out["stream_options"].(map[string]any)
	if _, has := opts["extra_field"]; has {
		t.Error("未知 stream_options 字段应剔除")
	}
	if opts["include_usage"] != true {
		t.Error("include_usage 应保留")
	}
	// 类型错误
	req2 := map[string]any{
		"model":          "x",
		"stream_options": map[string]any{"include_usage": "yes"},
	}
	if _, err := NormalizeResponsesRequest(req2); !errors.Is(err, ErrResponsesRequest) {
		t.Error("include_usage 非布尔应报错")
	}
}

// max_tool_calls 必须是正整数。
func TestResponsesNormalizeMaxToolCalls(t *testing.T) {
	req := map[string]any{"model": "x", "max_tool_calls": float64(5)}
	if _, err := NormalizeResponsesRequest(req); err != nil {
		t.Errorf("5 应通过，实际 %v", err)
	}
	for _, n := range []any{float64(0), float64(-1), 1.5} {
		req := map[string]any{"model": "x", "max_tool_calls": n}
		if _, err := NormalizeResponsesRequest(req); !errors.Is(err, ErrResponsesRequest) {
			t.Errorf("%v 应报错，实际 %v", n, err)
		}
	}
}

// HasUnknownResponsesFields 判断。
func TestHasUnknownResponsesFields(t *testing.T) {
	if HasUnknownResponsesFields(map[string]any{"model": "x", "input": "hi"}) {
		t.Error("已知字段不该判未知")
	}
	if !HasUnknownResponsesFields(map[string]any{"model": "x", "foo": 1}) {
		t.Error("未知字段应判出")
	}
	if !HasUnknownResponsesFields(map[string]any{
		"model":          "x",
		"stream_options": map[string]any{"bogus": 1},
	}) {
		t.Error("stream_options 里的未知字段应判出")
	}
}

// 不修改入参。
func TestResponsesNormalizeDoesNotMutate(t *testing.T) {
	req := map[string]any{
		"model":   "x",
		"unknown": "should stay in original",
	}
	_, err := NormalizeResponsesRequest(req)
	if err != nil {
		t.Fatal(err)
	}
	if _, has := req["unknown"]; !has {
		t.Error("不该修改入参")
	}
}
