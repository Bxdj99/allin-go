package gateway

import (
	"context"
	"encoding/json"
	"errors"
	"io"
	"log"
	"net/http"
	"strings"

	"allin/internal/bridge"
	"allin/internal/provider"
	"allin/internal/provider/workbuddy"
)

var (
	errBridgeWriterStopped = errors.New("跨协议翻译器已停止")
	errLoopGuard           = errors.New("上游输出陷入重复循环")
)

// sseBridgeWriter 是给网页版私有协议用的中转 Writer：上游包把 OpenAI SSE
// 写进来，这里喂给 sseInspector（抽 usage/复读熔断）并由翻译器写给客户端。
// 它本身不向客户端写字节，所以 Write 总是「接受」整块内容，只在上游包
// 应停止时返回错误。
type sseBridgeWriter struct {
	insp *sseInspector
	tr   *bridge.AnthropicStream
}

func (w *sseBridgeWriter) Write(p []byte) (int, error) {
	w.insp.feed(p)
	if w.insp.isTripped() {
		return 0, errLoopGuard
	}
	if w.tr.Failed() {
		return 0, errBridgeWriterStopped
	}
	return len(p), nil
}

// relayAnthropicStream 处理「Anthropic 客户端 + OpenAI 上游 + stream=true」。
//
// 上游是 OpenAI SSE；这里边读边用 sseInspector 抽 usage/做复读熔断，同时把
// 每一帧交给 bridge.AnthropicStream 翻译成 Anthropic 事件流写给客户端。
// 所有内容都必须经过转换器，不能直接透传（两种协议的事件结构完全不同）。
func (s *Server) relayAnthropicStream(w http.ResponseWriter, resp *http.Response, model string, thinking bool,
	providerID string, clientCtx context.Context, uc *usageCtx, sigScope string) {
	gate := newStreamGate(w)
	tr := bridge.NewAnthropicStream(gate, model, thinking)
	insp := &sseInspector{}
	insp.enableLoopGuard()
	var tap *workbuddy.Tap
	if sigScope != "" {
		tap = s.wbChatSig.NewTap(sigScope)
	}
	insp.onFrame = func(data string) {
		if tap != nil {
			tap.Feed(data)
		}
		tr.Feed(data)
	}

	// 上游忽略 stream:true、回了普通 JSON 的情况：不能把整个 JSON 喂给
	// 按行切帧的 inspector（没有换行会把整段缓冲住），单独处理。
	ct := resp.Header.Get("Content-Type")
	if ct != "" && !strings.Contains(ct, "text/event-stream") {
		raw, err := provider.ReadBounded(resp.Body, provider.MaxResponseBytes)
		if err != nil {
			tr.Fail("读取上游响应失败: " + err.Error())
		} else if frame, msg := openAICompletionFrame(raw); msg != "" {
			tr.Fail(msg)
		} else if len(frame) > 0 {
			insp.feed(append(append([]byte("data: "), frame...), '\n', '\n'))
		} else {
			// 2xx 但既不是 SSE、也解析不出 choices：旧实现会静默收尾成
			// 一条空的正常 Anthropic 消息并记成功。这里明确判失败。
			tr.Fail("上游返回了非 SSE 响应，但无法解析出 completion")
		}
		tr.Finish()
		if prob := insp.toolProblem(); prob != "" {
			log.Printf("[TOOL] %s/%s %s", providerID, model, prob)
			quality.RecordError("toolpair")
		}
		uc.record(providerID, model, err == nil && !tr.Failed(), insp.result())
		return
	}

	buf := make([]byte, 32<<10)
	var readErr error
	for {
		if clientCtx != nil && clientCtx.Err() != nil {
			break
		}
		n, err := resp.Body.Read(buf)
		if n > 0 {
			insp.feed(buf[:n])
			if tr.Failed() || insp.isTripped() {
				break
			}
		}
		if err != nil {
			readErr = err
			break
		}
	}
	// 先结算可能没有换行结尾的最后一帧（有些上游最后一行不带 \n），
	// 让翻译器吸收到最终 usage，再收尾。反过来会丢掉最后一帧的 input_tokens。
	finalUsage := insp.result()
	if trip := insp.tripped; trip != nil {
		log.Printf("[LOOP-GUARD] %s/%s 复读熔断(跨协议流): channel=%s reason=%s detail=%q",
			providerID, model, trip.Channel, trip.Reason, trip.Detail)
		tr.Fail("上游输出陷入重复循环，已自动中断以节省额度")
		quality.RecordError("loop_guard")
	}
	// 流在产出正文前就断了：翻译器只开了思考块，也没有 finish_reason。
	// 以前这种情况会安静地收尾成 end_turn，客户端看到一条「只有思考、没有回答」
	// 的正常消息；现在明确回 error，让客户端/用户知道是被中断而不是模型答完了。
	incomplete := tr.Incomplete()
	canceled := clientCtx != nil && errors.Is(clientCtx.Err(), context.Canceled)
	okFinal := resp.StatusCode < 400 && !tr.Failed()
	if canceled {
		// 客户端主动取消：既不算成功，也不算上游失败。
		uc.clientGone = true
		okFinal = false
	}
	if incomplete && !canceled {
		msg := "上游在生成回答时中断了连接（已收到的内容可能不完整）"
		if clientCtx != nil && errors.Is(clientCtx.Err(), context.DeadlineExceeded) {
			msg = "上游生成超时（单次尝试时限），回答可能不完整"
		} else if readErr != nil && !errors.Is(readErr, io.EOF) {
			msg += "：" + readErr.Error()
		}
		log.Printf("[STREAM-INCOMPLETE] %s/%s %s", providerID, model, msg)
		tr.Fail(msg + "；请重试或降低思考档位")
		quality.RecordError("stream_incomplete")
		okFinal = false
	}
	tr.Finish()
	if tap != nil {
		tap.Finish()
	}
	if prob := insp.toolProblem(); prob != "" && !canceled {
		log.Printf("[TOOL] %s/%s %s", providerID, model, prob)
		quality.RecordError("toolpair")
		// 工具调用不完整不能记成功：与非桥接路径保持同一口径。
		okFinal = false
	}
	uc.record(providerID, model, okFinal, finalUsage)
}

// openAICompletionFrame 把非流式的 OpenAI chat.completion 压成一帧伪 SSE
// delta，交给同一套转换器；返回 error 消息时表示上游明确报错。
func openAICompletionFrame(raw []byte) ([]byte, string) {
	var obj struct {
		Error *struct {
			Message string `json:"message"`
		} `json:"error"`
		Choices []struct {
			Message struct {
				Content          any    `json:"content"`
				ReasoningContent string `json:"reasoning_content"`
				ToolCalls        []any  `json:"tool_calls"`
			} `json:"message"`
			FinishReason string `json:"finish_reason"`
		} `json:"choices"`
		Usage any `json:"usage"`
	}
	if err := json.Unmarshal(raw, &obj); err != nil {
		return nil, ""
	}
	if obj.Error != nil {
		msg := obj.Error.Message
		if msg == "" {
			msg = "上游返回错误"
		}
		return nil, msg
	}
	if len(obj.Choices) == 0 {
		return nil, ""
	}
	m := obj.Choices[0].Message
	delta := map[string]any{}
	if s, ok := m.Content.(string); ok && s != "" {
		delta["content"] = s
	}
	if m.ReasoningContent != "" {
		delta["reasoning_content"] = m.ReasoningContent
	}
	if len(m.ToolCalls) > 0 {
		delta["tool_calls"] = m.ToolCalls
	}
	// 保留上游原始 finish_reason：length 要让翻译器给出截断提示，
	// tool_calls 要映射成 stop_reason=tool_use。只有缺失时才按内容兜底。
	finish := obj.Choices[0].FinishReason
	if finish == "" {
		if len(m.ToolCalls) > 0 {
			finish = "tool_calls"
		} else {
			finish = "stop"
		}
	}
	frame := map[string]any{
		"choices": []any{map[string]any{
			"index":         0,
			"delta":         delta,
			"finish_reason": finish,
		}},
	}
	if obj.Usage != nil {
		frame["usage"] = obj.Usage
	}
	b, err := json.Marshal(frame)
	if err != nil {
		return nil, ""
	}
	return b, ""
}
