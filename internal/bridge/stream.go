package bridge

import (
	"crypto/rand"
	"encoding/base64"
	"encoding/hex"
	"encoding/json"
	"fmt"
	"io"
	"strings"
)

// AnthropicStream 把 OpenAI Chat Completions 的 SSE 增量翻译成 Anthropic
// Messages 的事件流。
//
// 为什么需要状态机而不是逐帧替换：Anthropic 的流有结构——每个内容块必须先
// content_block_start、若干次 content_block_delta、再 content_block_stop，
// 块索引递增；整条消息还要用 message_start / message_delta / message_stop 包住。
// OpenAI 只给一串无结构的 delta，边界只能由我们在内容类型切换或流结束时推断。
//
// 移植自 38 服务器 workbuddy 的 _StreamTranslator（MIT），口径保持一致：
//   - 思考（reasoning_content）→ thinking 块，关闭时先发 signature_delta 再 stop；
//   - 文本 → text_delta；
//   - 工具参数 → input_json_delta，分片原样透传，由客户端拼接；
//   - message_delta 带累计 usage，input_tokens 要减去缓存命中/写入；
//   - 出错时先发 error 事件，再正常收尾（error 在 message_stop 之前）。
type AnthropicStream struct {
	w        io.Writer
	model    string
	thinking bool
	msgID    string

	started   bool
	ended     bool // 已见到 finish_reason：忽略后续内容帧
	finalized bool
	failed    bool

	textIndex  int
	toolIndex  int
	thinkIndex int
	nextIndex  int
	textSeen   bool
	toolSeen   bool
	thinkBuf   strings.Builder

	finishReason string

	// 上游原始 usage，发送时再转成 Anthropic 口径。
	inputTokens  int
	outputTokens int
	cacheRead    int
	cacheWrite   int
}

type flushWriter interface{ Flush() }

// NewAnthropicStream 建一个转换器。thinking 表示客户端是否启用了思考，
// 未启用时不回 thinking 块（否则不认这种块的客户端可能报错）。
func NewAnthropicStream(w io.Writer, model string, thinking bool) *AnthropicStream {
	return &AnthropicStream{
		w:          w,
		model:      model,
		thinking:   thinking,
		msgID:      "msg_" + randHex(20),
		textIndex:  -1,
		toolIndex:  -1,
		thinkIndex: -1,
	}
}

// Failed 表示已经写过 error 事件或输出失败，调用方应停止读上游。
func (t *AnthropicStream) Failed() bool { return t.failed }

// Incomplete 表示上游在产出任何正文/工具调用之前就断了，而且没有给
// finish_reason。典型场景是单次尝试超时：思考块收到一半，连接被取消。
// 调用方应发 error 事件，而不是让客户端看到一条「只有思考」的正常消息。
func (t *AnthropicStream) Incomplete() bool {
	return !t.failed && !t.textSeen && !t.toolSeen && t.finishReason == ""
}

// Fail 发一个 Anthropic error 事件。重复调用只发一次。
func (t *AnthropicStream) Fail(message string) {
	if t.failed {
		return
	}
	t.failed = true
	t.writeEvent("error", map[string]any{
		"type":  "error",
		"error": map[string]any{"type": "api_error", "message": message},
	})
}

// Feed 喂一帧 OpenAI SSE 的 data 内容（不含 "data:" 前缀）。
func (t *AnthropicStream) Feed(data string) {
	if t.failed || t.finalized {
		return
	}
	var obj struct {
		Choices []struct {
			Delta struct {
				ReasoningContent *string `json:"reasoning_content"`
				Reasoning        *string `json:"reasoning"`
				Content          *string `json:"content"`
				ToolCalls        []struct {
					ID       string `json:"id"`
					Function struct {
						Name      string `json:"name"`
						Arguments string `json:"arguments"`
					} `json:"function"`
				} `json:"tool_calls"`
			} `json:"delta"`
			Message struct {
				ReasoningContent *string `json:"reasoning_content"`
				Reasoning        *string `json:"reasoning"`
				Content          *string `json:"content"`
				ToolCalls        []struct {
					ID       string `json:"id"`
					Function struct {
						Name      string `json:"name"`
						Arguments string `json:"arguments"`
					} `json:"function"`
				} `json:"tool_calls"`
			} `json:"message"`
			FinishReason string `json:"finish_reason"`
		} `json:"choices"`
		Usage struct {
			PromptTokens           int `json:"prompt_tokens"`
			CompletionTokens       int `json:"completion_tokens"`
			PromptCacheHitTokens   int `json:"prompt_cache_hit_tokens"`
			PromptCacheWriteTokens int `json:"prompt_cache_write_tokens"`
		} `json:"usage"`
		Error *struct {
			Message string `json:"message"`
			Type    string `json:"type"`
		} `json:"error"`
	}
	if err := json.Unmarshal([]byte(data), &obj); err != nil {
		return
	}
	if obj.Error != nil {
		msg := obj.Error.Message
		if msg == "" {
			msg = "上游返回错误"
		}
		t.Fail(msg)
		return
	}
	t.accumulateUsage(obj.Usage.PromptTokens, obj.Usage.CompletionTokens,
		obj.Usage.PromptCacheHitTokens, obj.Usage.PromptCacheWriteTokens)
	// 已经见过 finish_reason：只继续吸收末尾的 usage 帧（有些上游在
	// finish 帧之后才单独发 usage），不再接受任何内容。
	if t.ended {
		return
	}
	if !t.started {
		t.startMessage()
	}
	if len(obj.Choices) == 0 {
		return
	}
	ch := obj.Choices[0]
	delta := ch.Delta
	// 少数上游非流式帧把内容放在 message 里。
	if delta.Content == nil && delta.ReasoningContent == nil && delta.Reasoning == nil && len(delta.ToolCalls) == 0 {
		delta = ch.Message
	}

	// 推理增量：只有客户端启用了思考才回；顺序上先于正文。
	if t.thinking {
		if s := firstNonEmpty(delta.ReasoningContent, delta.Reasoning); s != "" {
			if t.thinkIndex < 0 {
				t.openThink()
			}
			t.thinkBuf.WriteString(s)
			t.writeEvent("content_block_delta", map[string]any{
				"type":  "content_block_delta",
				"index": t.thinkIndex,
				"delta": map[string]any{"type": "thinking_delta", "thinking": s},
			})
		}
	}

	if delta.Content != nil && *delta.Content != "" {
		// 切到正文前先关思考块（含签名），再关工具块。
		t.closeThink()
		t.textSeen = true
		if t.toolIndex >= 0 {
			t.closeBlock(t.toolIndex)
			t.toolIndex = -1
		}
		if t.textIndex < 0 {
			t.textIndex = t.nextIndex
			t.nextIndex++
			t.writeEvent("content_block_start", map[string]any{
				"type":  "content_block_start",
				"index": t.textIndex,
				"content_block": map[string]any{
					"type": "text",
					"text": "",
				},
			})
		}
		t.writeEvent("content_block_delta", map[string]any{
			"type":  "content_block_delta",
			"index": t.textIndex,
			"delta": map[string]any{"type": "text_delta", "text": *delta.Content},
		})
	}

	for _, call := range delta.ToolCalls {
		// 文本块与工具块不能并存：切到工具前先关文本；思考块同理。
		t.closeThink()
		if t.textIndex >= 0 {
			t.closeBlock(t.textIndex)
			t.textIndex = -1
		}
		if call.Function.Name != "" {
			if t.toolIndex >= 0 {
				t.closeBlock(t.toolIndex)
			}
			t.toolIndex = t.nextIndex
			t.nextIndex++
			t.toolSeen = true
			id := call.ID
			if id == "" {
				id = "toolu_" + randHex(12)
			}
			t.writeEvent("content_block_start", map[string]any{
				"type":  "content_block_start",
				"index": t.toolIndex,
				"content_block": map[string]any{
					"type":  "tool_use",
					"id":    id,
					"name":  call.Function.Name,
					"input": map[string]any{},
				},
			})
		}
		if args := call.Function.Arguments; args != "" && t.toolIndex >= 0 {
			t.writeEvent("content_block_delta", map[string]any{
				"type":  "content_block_delta",
				"index": t.toolIndex,
				"delta": map[string]any{"type": "input_json_delta", "partial_json": args},
			})
		}
	}

	if ch.FinishReason != "" {
		// 先记下 finish_reason，但不在这里发 message_delta：
		// 上游常在 finish 帧之后再来一帧「只有 usage」的数据，
		// 提前收尾会丢掉最终 input_tokens（客户端整条流就看不到真实输入量）。
		t.finishReason = ch.FinishReason
		t.ended = true
		t.closeThink()
		if t.textIndex >= 0 {
			t.closeBlock(t.textIndex)
			t.textIndex = -1
		}
		if t.toolIndex >= 0 {
			t.closeBlock(t.toolIndex)
			t.toolIndex = -1
		}
	}
}

// Finish 收尾：补 message_start（如还没发）、关块、发 message_delta + message_stop。
// 幂等。调用方应在读完上游后调用，哪怕流被中断也要调，客户端才能正常结束。
func (t *AnthropicStream) Finish() {
	if t.finalized {
		return
	}
	t.finalized = true
	if !t.started {
		t.startMessage()
	}
	t.closeThink()
	if t.textIndex >= 0 {
		t.closeBlock(t.textIndex)
		t.textIndex = -1
	}
	if t.toolIndex >= 0 {
		t.closeBlock(t.toolIndex)
		t.toolIndex = -1
	}

	// max_tokens 被思考吃光：上游只回了 reasoning，没有正文，finish_reason=length。
	// 插一句可见提示，否则客户端显示一条完全空白的回复，用户以为模型坏了。
	if t.finishReason == "length" && t.thinking && !t.textSeen && !t.toolSeen && t.thinkBuf.Len() > 0 {
		idx := t.nextIndex
		t.nextIndex++
		t.writeEvent("content_block_start", map[string]any{
			"type":  "content_block_start",
			"index": idx,
			"content_block": map[string]any{
				"type": "text",
				"text": "",
			},
		})
		t.writeEvent("content_block_delta", map[string]any{
			"type":  "content_block_delta",
			"index": idx,
			"delta": map[string]any{"type": "text_delta", "text": ThinkingTruncationNotice},
		})
		t.closeBlock(idx)
		t.textSeen = true
	}

	reason := t.finishReason
	if reason == "" && t.toolSeen {
		reason = "tool_calls"
	}
	usage := map[string]any{
		"input_tokens":                maxInt(0, t.inputTokens-t.cacheRead-t.cacheWrite),
		"cache_read_input_tokens":     t.cacheRead,
		"cache_creation_input_tokens": t.cacheWrite,
		"output_tokens":               t.outputTokens,
	}
	t.writeEvent("message_delta", map[string]any{
		"type":  "message_delta",
		"delta": map[string]any{"stop_reason": stopReason(reason), "stop_sequence": nil},
		"usage": usage,
	})
	t.writeEvent("message_stop", map[string]any{"type": "message_stop"})
}

func (t *AnthropicStream) startMessage() {
	t.started = true
	t.writeEvent("message_start", map[string]any{
		"type": "message_start",
		"message": map[string]any{
			"id":            t.msgID,
			"type":          "message",
			"role":          "assistant",
			"model":         t.model,
			"content":       []any{},
			"stop_reason":   nil,
			"stop_sequence": nil,
			"usage":         map[string]any{"input_tokens": t.inputTokens, "output_tokens": 0},
		},
	})
}

func (t *AnthropicStream) openThink() {
	t.thinkIndex = t.nextIndex
	t.nextIndex++
	t.writeEvent("content_block_start", map[string]any{
		"type":  "content_block_start",
		"index": t.thinkIndex,
		"content_block": map[string]any{
			"type":     "thinking",
			"thinking": "",
		},
	})
}

// closeThink 先发 signature_delta 再 stop。顺序不能反：块关闭后到达的 delta
// 会被客户端丢弃，签名就白发了。
func (t *AnthropicStream) closeThink() {
	if t.thinkIndex < 0 {
		return
	}
	idx := t.thinkIndex
	t.thinkIndex = -1
	t.writeEvent("content_block_delta", map[string]any{
		"type":  "content_block_delta",
		"index": idx,
		"delta": map[string]any{
			"type":      "signature_delta",
			"signature": encodeCredential(t.thinkBuf.String()),
		},
	})
	t.closeBlock(idx)
}

func (t *AnthropicStream) closeBlock(index int) {
	if index < 0 {
		return
	}
	t.writeEvent("content_block_stop", map[string]any{
		"type":  "content_block_stop",
		"index": index,
	})
}

func (t *AnthropicStream) accumulateUsage(prompt, completion, hit, write int) {
	if prompt > 0 {
		t.inputTokens = prompt
	}
	if completion > 0 {
		t.outputTokens = completion
	}
	if hit > 0 {
		t.cacheRead = hit
	}
	if write > 0 {
		t.cacheWrite = write
	}
}

func (t *AnthropicStream) writeEvent(name string, payload map[string]any) {
	b, err := json.Marshal(payload)
	if err != nil {
		t.failed = true
		return
	}
	if _, err := fmt.Fprintf(t.w, "event: %s\ndata: %s\n\n", name, b); err != nil {
		t.failed = true
		return
	}
	if f, ok := t.w.(flushWriter); ok {
		f.Flush()
	}
}

// stopReason 把 OpenAI 的 finish_reason 映射成 Anthropic 的 stop_reason。
func stopReason(reason string) string {
	switch reason {
	case "stop":
		return "end_turn"
	case "length":
		return "max_tokens"
	case "tool_calls", "function_call":
		return "tool_use"
	case "content_filter":
		return "end_turn"
	default:
		return "end_turn"
	}
}

// encodeCredential 把推理原文编码成客户端可回传的签名串，前缀与 38 一致。
func encodeCredential(text string) string {
	return "wbm1:" + base64.URLEncoding.EncodeToString([]byte(text))
}

func firstNonEmpty(a, b *string) string {
	if a != nil && *a != "" {
		return *a
	}
	if b != nil {
		return *b
	}
	return ""
}

func maxInt(a, b int) int {
	if a > b {
		return a
	}
	return b
}

func randHex(n int) string {
	if n <= 0 {
		return ""
	}
	buf := make([]byte, (n+1)/2)
	if _, err := rand.Read(buf); err != nil {
		return strings.Repeat("0", n)
	}
	return hex.EncodeToString(buf)[:n]
}
