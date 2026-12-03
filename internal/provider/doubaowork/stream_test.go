package doubaowork

import (
	"bytes"
	"encoding/json"
	"strings"
	"testing"
)

// 造一个 patch 式 SSE 流
func sseOf(events ...string) string {
	var b strings.Builder
	for _, e := range events {
		b.WriteString(e)
	}
	return b.String()
}

func ev(name, data string) string {
	return "event: " + name + "\ndata: " + data + "\n\n"
}

// 核心：累积快照式文本要转成正确增量
func TestStreamCumulativeDeltas(t *testing.T) {
	// 三次 patch，text 是累积全文
	body := sseOf(
		ev("SSE_ACK", `{"ack_client_meta":{"conversation_id":"123456"}}`),
		ev("STREAM_CHUNK", `{"message_id":"m1","patch_op":[{"patch_object":1,"patch_type":2,"patch_value":{"content_block":[{"block_type":10000,"block_id":"b1","content":{"text_block":{"text":"你"}}}]}}]}`),
		ev("STREAM_CHUNK", `{"message_id":"m1","patch_op":[{"patch_object":1,"patch_type":2,"patch_value":{"content_block":[{"block_type":10000,"block_id":"b1","content":{"text_block":{"text":"你好"}}}]}}]}`),
		ev("STREAM_CHUNK", `{"message_id":"m1","patch_op":[{"patch_object":1,"patch_type":2,"patch_value":{"content_block":[{"block_type":10000,"block_id":"b1","content":{"text_block":{"text":"你好世界"}}}]}}]}`),
		ev("SSE_REPLY_END", `{"end_type":3}`),
	)

	var out bytes.Buffer
	ds := NewStream(strings.NewReader(body), &Prepared{}, "test-model", &out)
	if err := ds.Run(); err != nil {
		t.Fatalf("err=%v", err)
	}
	if err := ds.Finish(); err != nil {
		t.Fatalf("finish err=%v", err)
	}

	if ds.ConversationID() != "123456" {
		t.Errorf("conversation_id 应解析出来，实际 %q", ds.ConversationID())
	}
	if ds.FullText() != "你好世界" {
		t.Errorf("全文应是最新快照，实际 %q", ds.FullText())
	}

	// 校验增量拼起来等于全文
	var got strings.Builder
	for _, line := range strings.Split(out.String(), "\n") {
		line = strings.TrimSpace(line)
		if !strings.HasPrefix(line, "data: ") {
			continue
		}
		payload := strings.TrimPrefix(line, "data: ")
		if payload == "[DONE]" {
			continue
		}
		var chunk map[string]any
		if json.Unmarshal([]byte(payload), &chunk) != nil {
			continue
		}
		choices, _ := chunk["choices"].([]any)
		for _, rawChoice := range choices {
			choice, _ := rawChoice.(map[string]any)
			delta, _ := choice["delta"].(map[string]any)
			if c, ok := delta["content"].(string); ok {
				got.WriteString(c)
			}
		}
	}
	if got.String() != "你好世界" {
		t.Errorf("增量拼起来应是「你好世界」，实际 %q", got.String())
	}
}

// 用量从 patch_object=50 里取
func TestStreamUsage(t *testing.T) {
	body := sseOf(
		ev("STREAM_CHUNK", `{"message_id":"m1","patch_op":[{"patch_object":50,"patch_value":{"ext":{"context_window_usage":"{\"input_tokens\":100,\"output_tokens\":20,\"cache_read_tokens\":60}"}}}]}`),
		ev("STREAM_CHUNK", `{"message_id":"m1","patch_op":[{"patch_object":1,"patch_type":2,"patch_value":{"content_block":[{"block_type":10000,"block_id":"b1","content":{"text_block":{"text":"答案"}}}]}}]}`),
		ev("SSE_REPLY_END", `{"end_type":3}`),
	)
	var out bytes.Buffer
	ds := NewStream(strings.NewReader(body), &Prepared{}, "m", &out)
	if err := ds.Run(); err != nil {
		t.Fatal(err)
	}
	u := ds.Usage()
	if u == nil {
		t.Fatal("应取到用量")
	}
	if f, _ := u["input_tokens"].(float64); f != 100 {
		t.Errorf("input_tokens=100，实际 %v", u["input_tokens"])
	}
	norm := normalizeUsage(u)
	if norm["prompt_tokens"] != int64(100) || norm["completion_tokens"] != int64(20) {
		t.Errorf("归一化不对: %v", norm)
	}
	if norm["total_tokens"] != int64(120) {
		t.Errorf("total 应为 120，实际 %v", norm["total_tokens"])
	}
	d, _ := norm["prompt_tokens_details"].(map[string]any)
	if d["cached_tokens"] != int64(60) {
		t.Errorf("cached_tokens=60，实际 %v", d["cached_tokens"])
	}
}

// 上游报错要中断
func TestStreamError(t *testing.T) {
	body := sseOf(ev("STREAM_ERROR", `{"message":"模型不可用"}`))
	var out bytes.Buffer
	ds := NewStream(strings.NewReader(body), &Prepared{}, "m", &out)
	err := ds.Run()
	if err == nil {
		t.Fatal("应返回错误")
	}
	if !strings.Contains(err.Error(), "模型不可用") {
		t.Errorf("错误信息应带上游原话，实际 %v", err)
	}
}

// 没有正文要报错（不能静默成功）
func TestStreamNoContent(t *testing.T) {
	body := sseOf(ev("SSE_ACK", `{}`), ev("SSE_REPLY_END", `{"end_type":3}`))
	var out bytes.Buffer
	ds := NewStream(strings.NewReader(body), &Prepared{}, "m", &out)
	if err := ds.Run(); err == nil {
		t.Error("没有正文应报错")
	}
}

// 多 block 各自累积
func TestStreamMultipleBlocks(t *testing.T) {
	body := sseOf(
		ev("STREAM_CHUNK", `{"message_id":"m","patch_op":[{"patch_object":1,"patch_type":2,"patch_value":{"content_block":[{"block_type":10000,"block_id":"a","content":{"text_block":{"text":"第一段"}}}]}}]}`),
		ev("STREAM_CHUNK", `{"message_id":"m","patch_op":[{"patch_object":1,"patch_type":2,"patch_value":{"content_block":[{"block_type":10000,"block_id":"b","content":{"text_block":{"text":"第二段"}}}]}}]}`),
		ev("SSE_REPLY_END", `{"end_type":3}`),
	)
	var out bytes.Buffer
	ds := NewStream(strings.NewReader(body), &Prepared{}, "m", &out)
	if err := ds.Run(); err != nil {
		t.Fatal(err)
	}
	full := ds.FullText()
	if !strings.Contains(full, "第一段") || !strings.Contains(full, "第二段") {
		t.Errorf("两个 block 都应保留，实际 %q", full)
	}
}

// 收尾帧形状
func TestStreamFinishShape(t *testing.T) {
	body := sseOf(
		ev("STREAM_CHUNK", `{"message_id":"m","patch_op":[{"patch_object":1,"patch_type":2,"patch_value":{"content_block":[{"block_type":10000,"block_id":"a","content":{"text_block":{"text":"好"}}}]}}]}`),
		ev("SSE_REPLY_END", `{"end_type":3}`),
	)
	var out bytes.Buffer
	ds := NewStream(strings.NewReader(body), &Prepared{}, "m", &out)
	if err := ds.Run(); err != nil {
		t.Fatal(err)
	}
	if err := ds.Finish(); err != nil {
		t.Fatal(err)
	}
	s := out.String()
	if !strings.HasSuffix(s, "data: [DONE]\n\n") {
		t.Error("应以 [DONE] 结尾")
	}
	// 最后一帧应带 finish_reason
	idx := strings.LastIndex(s, "finish_reason")
	if idx < 0 {
		t.Error("应有 finish_reason 帧")
	}
}
