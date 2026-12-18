package doubaowork

import (
	"bufio"
	"encoding/json"
	"fmt"
	"io"
	"strings"
)

// patch 式 SSE 转 OpenAI chunk。
//
// 上游事件种类（实测）：
//   SSE_ACK          确认，带 conversation_id
//   STREAM_CHUNK     增量补丁，patch_op[] 里才是真内容
//   STREAM_MSG_NOTIFY 整段消息快照
//   FULL_MSG_NOTIFY   完整消息（user_type=2 才是 assistant）
//   SSE_REPLY_END    end_type=3 表示正常结束
//   STREAM_ERROR / error_code!=0 报错
//
// patch_op 的语义：
//   patch_object=1  content_block（文本块）
//   patch_object=50 ext（context_window_usage 等用量）
//   patch_type=2    追加；其它值表示整块替换
//
// 文本块的文本是**累积快照**不是增量：同一 block_id 每次给的 text 都是
// 「到目前为止的全文」。所以要按 block 记全文，取差量发给客户端。

const (
	frameLimit = 1 << 20
	totalLimit = 12 << 20
)

// blockState 是一个内容块的当前状态。
type blockState struct {
	text string
}

// Stream 把上游 patch 流转换成 OpenAI SSE。
type Stream struct {
	reader    *bufio.Reader
	prepared  *Prepared
	model     string
	out       io.Writer
	blocks    map[string]*blockState
	emitted   map[string]int // 每个 block 已发出的字节数
	usage     map[string]any
	convID    string
	finished  bool
	produced  bool
	sentTotal int
	// chunk 组装
	id      string
	created int64
	first   bool
}

// NewStream 构造一个流转换器。
func NewStream(src io.Reader, p *Prepared, model string, out io.Writer) *Stream {
	return &Stream{
		reader:   bufio.NewReaderSize(src, 64<<10),
		prepared: p,
		model:    model,
		out:      out,
		blocks:   map[string]*blockState{},
		emitted:  map[string]int{},
		id:       "chatcmpl-" + strings.ReplaceAll(newUUID(), "-", "")[:24],
		created:  nowSeconds(),
		first:    true,
	}
}

// ConversationID 返回上游分配的会话 id（可能为空）。
func (s *Stream) ConversationID() string { return s.convID }

// Usage 返回上游报告的用量（可能为 nil）。
func (s *Stream) Usage() map[string]any { return s.usage }

// Run 跑完整个流，边转边写。
func (s *Stream) Run() error {
	for !s.finished {
		event, data, err := s.readEvent()
		if err != nil {
			if err == io.EOF {
				if !s.produced {
					return fmt.Errorf("豆包事件流没有回复正文")
				}
				break
			}
			return err
		}
		if data == "" {
			continue
		}
		if err := s.handle(event, data); err != nil {
			return err
		}
	}
	if !s.produced {
		return fmt.Errorf("豆包事件流没有回复正文")
	}
	return nil
}

// readEvent 读一个 SSE 事件（event + data）。
func (s *Stream) readEvent() (string, string, error) {
	for {
		event, data, err := s.readEventFrame()
		if err != nil {
			return "", "", err
		}
		if data != "" {
			return event, data, nil
		}
		// SSE 注释/空帧是合法心跳；循环跳过，不能递归，否则长连接心跳会持续增长调用栈。
	}
}

func (s *Stream) readEventFrame() (string, string, error) {
	event := "message"
	var data strings.Builder
	hasData := false
	frameSize := 0

	for {
		line, err := s.readLine()
		if err != nil {
			if err == io.EOF && (hasData || frameSize > 0) {
				break
			}
			return "", "", err
		}
		frameSize += len(line)
		if frameSize > frameLimit {
			return "", "", fmt.Errorf("豆包事件帧超过大小限制")
		}
		if line == "" {
			break
		}
		if strings.HasPrefix(line, ":") {
			continue
		}
		if strings.HasPrefix(line, "event:") {
			event = strings.TrimSpace(line[6:])
			continue
		}
		if strings.HasPrefix(line, "data:") {
			if hasData {
				data.WriteByte('\n')
			}
			data.WriteString(strings.TrimSpace(line[5:]))
			hasData = true
		}
	}
	if !hasData {
		if frameSize > 0 {
			return "", "", nil
		}
		return "", "", io.EOF
	}
	s.sentTotal += frameSize
	if s.sentTotal > totalLimit {
		return "", "", fmt.Errorf("豆包流超过大小限制")
	}
	return event, data.String(), nil
}

func (s *Stream) readLine() (string, error) {
	line, err := s.reader.ReadString('\n')
	if err != nil {
		if err == io.EOF && line != "" {
			return strings.TrimRight(line, "\r\n"), nil
		}
		return "", err
	}
	return strings.TrimRight(line, "\r\n"), nil
}

// handle 处理一个事件。
func (s *Stream) handle(event, data string) error {
	var obj map[string]any
	_ = json.Unmarshal([]byte(data), &obj)

	switch event {
	case "SSE_ACK":
		if meta, ok := obj["ack_client_meta"].(map[string]any); ok {
			if cid, ok := meta["conversation_id"].(string); ok && cid != "" {
				s.convID = cid
			}
		}
		return nil

	case "gateway-error", "STREAM_ERROR":
		return streamUpstreamErr(data, obj)

	case "SSE_REPLY_END":
		if endType, _ := obj["end_type"].(float64); int(endType) == 3 {
			s.finished = true
		}
		return nil

	case "FULL_MSG_NOTIFY":
		if msg, ok := obj["message"].(map[string]any); ok {
			if ut, _ := msg["user_type"].(float64); int(ut) == 2 {
				mid, _ := msg["message_id"].(string)
				return s.applyBlocks(mid, contentBlocks(msg["content"]))
			}
		}
		return nil

	case "STREAM_MSG_NOTIFY":
		mid := ""
		if meta, ok := obj["meta"].(map[string]any); ok {
			mid, _ = meta["message_id"].(string)
		}
		return s.applyBlocks(mid, contentBlocks(obj["content"]))

	case "STREAM_CHUNK":
		mid, _ := obj["message_id"].(string)
		patches, _ := obj["patch_op"].([]any)
		for _, rawPatch := range patches {
			patch, ok := rawPatch.(map[string]any)
			if !ok {
				continue
			}
			objType, _ := patch["patch_object"].(float64)
			val, _ := patch["patch_value"].(map[string]any)
			if int(objType) == 50 {
				// ext：取用量
				if ext, ok := val["ext"].(map[string]any); ok {
					if raw, ok := ext["context_window_usage"].(string); ok && raw != "" {
						var u map[string]any
						if json.Unmarshal([]byte(raw), &u) == nil {
							s.usage = u
						}
					}
				}
				continue
			}
			if int(objType) != 1 || val == nil {
				continue
			}
			if err := s.applyBlocks(mid, contentBlocks(val["content_block"])); err != nil {
				return err
			}
		}
		return nil
	}

	// 通用错误判定
	if code, ok := obj["error_code"].(float64); ok && code != 0 {
		return streamUpstreamErr(data, obj)
	}
	if details, ok := obj["error_details"].(map[string]any); ok {
		if hasErr, _ := details["has_error"].(bool); hasErr {
			return streamUpstreamErr(data, obj)
		}
	}
	return nil
}

// contentBlocks 从 content 字段取 block 数组。
func contentBlocks(v any) []map[string]any {
	arr, ok := v.([]any)
	if !ok {
		return nil
	}
	out := make([]map[string]any, 0, len(arr))
	for _, raw := range arr {
		if b, ok := raw.(map[string]any); ok {
			out = append(out, b)
		}
	}
	return out
}

// applyBlocks 应用一批内容块，把新增文本发给客户端。
func (s *Stream) applyBlocks(msgID string, blocks []map[string]any) error {
	for _, b := range blocks {
		bt, _ := b["block_type"].(float64)
		// 只处理文本块（10000）；思考块后续再支持
		if int(bt) != 10000 {
			continue
		}
		bid, _ := b["block_id"].(string)
		if bid == "" {
			bid = msgID
		}
		if bid == "" {
			bid = "default"
		}

		content, _ := b["content"].(map[string]any)
		if content == nil {
			continue
		}
		textBlock, _ := content["text_block"].(map[string]any)
		if textBlock == nil {
			continue
		}
		full, _ := textBlock["text"].(string)

		st := s.blocks[bid]
		if st == nil {
			st = &blockState{}
			s.blocks[bid] = st
		}
		st.text = full

		// 文本是累积快照：取比上次多出来的部分
		sent := s.emitted[bid]
		if len(full) <= sent {
			continue
		}
		delta := full[sent:]
		s.emitted[bid] = len(full)
		if delta == "" {
			continue
		}
		if err := s.writeDelta(delta); err != nil {
			return err
		}
		s.produced = true
	}
	return nil
}

// writeDelta 写一帧 OpenAI 增量。
func (s *Stream) writeDelta(content string) error {
	delta := map[string]any{"content": content}
	if s.first {
		delta["role"] = "assistant"
		s.first = false
	}
	return s.writeChunk(map[string]any{
		"id":      s.id,
		"object":  "chat.completion.chunk",
		"created": s.created,
		"model":   s.model,
		"choices": []any{map[string]any{"index": 0, "delta": delta}},
	})
}

// Finish 收尾：写 usage 帧 + finish 帧 + [DONE]。
func (s *Stream) Finish() error {
	if s.usage != nil {
		if err := s.writeChunk(map[string]any{
			"id": s.id, "object": "chat.completion.chunk", "created": s.created,
			"model": s.model, "choices": []any{}, "usage": normalizeUsage(s.usage),
		}); err != nil {
			return err
		}
	}
	if err := s.writeChunk(map[string]any{
		"id": s.id, "object": "chat.completion.chunk", "created": s.created,
		"model":   s.model,
		"choices": []any{map[string]any{"index": 0, "delta": map[string]any{}, "finish_reason": "stop"}},
	}); err != nil {
		return err
	}
	_, err := io.WriteString(s.out, "data: [DONE]\n\n")
	return err
}

func (s *Stream) writeChunk(v map[string]any) error {
	b, err := json.Marshal(v)
	if err != nil {
		return err
	}
	_, err = io.WriteString(s.out, "data: "+string(b)+"\n\n")
	return err
}

// FullText 返回累积的正文（非流式聚合用）。
func (s *Stream) FullText() string {
	var b strings.Builder
	for _, st := range s.blocks {
		b.WriteString(st.text)
	}
	return b.String()
}

// normalizeUsage 把豆包的用量字段转成 OpenAI 形状。
func normalizeUsage(u map[string]any) map[string]any {
	out := map[string]any{}
	get := func(keys ...string) (int64, bool) {
		for _, k := range keys {
			if v, ok := u[k]; ok {
				if f, ok := v.(float64); ok {
					return int64(f), true
				}
			}
		}
		return 0, false
	}
	in, okIn := get("input_tokens", "inputTokens", "prompt_tokens")
	outT, okOut := get("output_tokens", "outputTokens", "completion_tokens")
	cache, okCache := get("cache_read_tokens", "cacheReadTokens", "cached_tokens")
	if okIn {
		out["prompt_tokens"] = in
	}
	if okOut {
		out["completion_tokens"] = outT
	}
	if okIn && okOut {
		out["total_tokens"] = in + outT
	}
	if okCache && cache > 0 {
		out["prompt_tokens_details"] = map[string]any{"cached_tokens": cache}
	}
	if len(out) == 0 {
		return nil
	}
	return out
}

// safeMsg 从错误对象里取可读消息。
func safeMsg(obj map[string]any, raw string) string {
	if m, ok := obj["message"].(string); ok && m != "" {
		return m
	}
	if m, ok := obj["msg"].(string); ok && m != "" {
		return m
	}
	if len(raw) > 300 {
		return raw[:300]
	}
	return raw
}

// streamUpstreamErr 构造流内错误，并优先识别滑块验证。
//
// 关键：豆包的滑块验证**不是在 HTTP 层返回的**，而是 200 + SSE 流里
// 推一帧 error_code=710022004。所以必须在流解析这一层检测，
// 光在 Chat() 里看状态码永远抓不到（实测两次都打到上游才失败）。
func streamUpstreamErr(data string, obj map[string]any) error {
	if ce := DetectCaptcha(data); ce != nil {
		return ce
	}
	code := ""
	if v, ok := obj["error_code"].(float64); ok {
		code = fmt.Sprintf(" code=%v", int64(v))
	}
	return fmt.Errorf("豆包上游错误%s: %s", code, safeMsg(obj, data))
}
