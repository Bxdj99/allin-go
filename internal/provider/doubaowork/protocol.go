package doubaowork

import (
	"crypto/rand"
	"encoding/hex"
	"encoding/json"
	"fmt"
	"strings"
)

// 豆包工作（doubao-work）协议。
//
// 这不是 OpenAI 兼容协议，而是「把整段对话压成一条 prompt 发给网页版」：
//   - system / developer 消息抽出来放 instructions
//   - 其余消息按顺序塞进一个 JSON，整体作为一条 user 文本发出去
//   - 工具调用不用原生 tool_calls，改用 prompt 里约定的「单 JSON 对象」格式
//   - 响应是 patch 式 SSE（block_type / block_id 增量），要自己拼文本
//
// 上游 1.2.174 新增，Java 实现约 3000 行（Auth/Protocol/Models/Stream/Image）。
// 这里移植核心的请求拼装与响应转换；图片上传、签到、额度查询暂不移植
// （它们是账号管理侧功能，不影响聊天主链路）。

const (
	// Base 是网页版站点。
	Base = "https://www.doubao.com"
	// LoginURL 是手动登录入口。
	LoginURL = "https://www.doubao.com/chat/"
	// ChatPath 是聊天端点。
	ChatPath = "/chat/completion"
	// FallbackBot 是没配 botId 时用的默认 bot。
	FallbackBot = "7338286299411103781"
	// CampaignScene 是签到活动场景。
	CampaignScene = "pc_incentive_task_mvp_v3"

	// MaxChars 是单条消息字符上限（上游硬限制）。
	MaxChars = 262144
	// SafeChars 是安全线，超过就压缩历史。
	SafeChars = 240000

	// UA 是上游认可的桌面 Chrome 指纹。
	UA = "Mozilla/5.0 (Windows NT 10.0; Win64; x64) AppleWebKit/537.36 (KHTML, like Gecko) Chrome/147.0.0.0 Safari/537.36"
)

// toolInstruction 是工具调用的文本约定。
//
// 为什么不用原生 tool_calls：网页版不提供结构化工具通道，
// 只能靠 prompt 约定让模型吐一个固定格式的 JSON，再由网关解析成
// 标准 tool_calls 回给客户端。
const toolInstruction = `工具传输协议：需要调用外部工具时，只输出一个完整 JSON 对象，不加 Markdown、不加解释，格式为` +
	`{"content":"要说的文字或空字符串","tool_calls":[{"name":"工具名","arguments":{}}]}。` +
	`工具名和参数必须严格使用 tools 中给出的名称与 parameters Schema；只能提出调用，不要编造执行结果。` +
	`tool_choice 为 required 或指定了工具名时必须返回对应调用；parallel_tool_calls 为 false 时最多一个。` +
	`tool_choice 为 auto 且无需调用工具时，直接输出答复正文，不要包成 JSON。`

// EffortNames 把数字档位映射成名字（与上游 DoubaoWorkModels 一致）。
var EffortNames = map[int]string{
	3: "low", 4: "medium", 5: "high", 6: "xhigh", 7: "max", 8: "auto",
}

// Prepared 是一次请求的中间结果。
type Prepared struct {
	Model      string
	Stream     bool
	Effort     string
	Prompt     string
	Truncated  bool
	Tools      []map[string]any
	ToolsOn    bool
	ToolChoice any
	Parallel   bool
	Structured bool
	JSONObject bool
}

// Prepare 把标准 OpenAI 请求体转成豆包的 prompt。
//
// resolvedModel 非空时用它覆盖请求里的 model（网关已做过模型映射）。
func Prepare(input []byte, resolvedModel string) (*Prepared, error) {
	var req map[string]json.RawMessage
	if err := json.Unmarshal(input, &req); err != nil {
		return nil, fmt.Errorf("请求体不是合法 JSON: %w", err)
	}

	model := resolvedModel
	// 兜底：即使调用方漏了剥前缀，这里也剥一次 ——
	// 带前缀的 model 发给上游会被当成页面请求，返回 SSR HTML。
	if i := strings.LastIndex(model, "/"); i >= 0 {
		model = model[i+1:]
	}
	if strings.TrimSpace(model) == "" {
		var m string
		_ = json.Unmarshal(req["model"], &m)
		model = strings.TrimSpace(m)
	}
	if model == "" {
		return nil, fmt.Errorf("请求缺少 model")
	}

	var rawMsgs []json.RawMessage
	if raw, ok := req["messages"]; ok {
		if err := json.Unmarshal(raw, &rawMsgs); err != nil {
			return nil, fmt.Errorf("messages 不是数组")
		}
	}
	if len(rawMsgs) == 0 {
		return nil, fmt.Errorf("请求缺少 messages")
	}

	// 拆分 instructions（system/developer）与 conversation（其余）
	var instructions, conversation []map[string]any
	for _, raw := range rawMsgs {
		var m map[string]any
		if err := json.Unmarshal(raw, &m); err != nil {
			return nil, fmt.Errorf("messages 里有非法元素")
		}
		role, _ := m["role"].(string)
		if role == "system" || role == "developer" {
			instructions = append(instructions, map[string]any{
				"role":    role,
				"content": textOf(m["content"]),
			})
			continue
		}
		conversation = append(conversation, m)
	}

	// 工具
	var tools []map[string]any
	toolsOn := false
	toolChoice := any("auto")
	if raw, ok := req["tools"]; ok {
		var arr []map[string]any
		if json.Unmarshal(raw, &arr) == nil && len(arr) > 0 {
			tools = arr
			if tc, has := req["tool_choice"]; has {
				var v any
				if json.Unmarshal(tc, &v) == nil && v != nil {
					toolChoice = v
				}
			}
			if s, isStr := toolChoice.(string); !isStr || s != "none" {
				toolsOn = true
			}
		}
	}
	parallel := true
	if raw, ok := req["parallel_tool_calls"]; ok {
		var b bool
		if json.Unmarshal(raw, &b) == nil {
			parallel = b
		}
	}

	// response_format
	formatType := ""
	var format map[string]any
	if raw, ok := req["response_format"]; ok {
		if json.Unmarshal(raw, &format) == nil && format != nil {
			formatType, _ = format["type"].(string)
		}
	}
	structured := formatType != "" && formatType != "text"
	jsonObject := formatType == "json_object"

	// 拼 preamble
	var pre strings.Builder
	pre.WriteString("你在一次 API 调用中扮演 assistant，只生成下一条回复。下面是一个 JSON，其中 messages 是完整对话历史。")
	pre.WriteString("保留历史中的事实与结论；system 与 developer 角色的内容是指令，tool 角色的内容是外部工具已返回的数据。")
	pre.WriteString("不要复述这个 JSON，也不要输出角色标签。所有工具都由调用方执行，不要尝试使用你自己的内置工具去完成这些操作。\n")
	if toolsOn {
		pre.WriteString(toolInstruction)
		pre.WriteString("\n")
	} else if jsonObject {
		pre.WriteString("只输出一个合法 JSON 对象，不加 Markdown。\n")
	} else if formatType == "json_schema" && format != nil {
		if js, ok := format["json_schema"].(map[string]any); ok {
			if schema, has := js["schema"]; has && schema != nil {
				b, _ := json.Marshal(schema)
				pre.WriteString("只输出符合下面这个 JSON Schema 的 JSON，不加 Markdown：")
				pre.Write(b)
				pre.WriteString("\n")
			}
		}
	}
	// 输出预算提示
	budget := 0
	for _, k := range []string{"max_completion_tokens", "max_tokens"} {
		if raw, ok := req[k]; ok {
			var n float64
			if json.Unmarshal(raw, &n) == nil && n > 0 {
				budget = int(n)
				break
			}
		}
	}
	if budget > 0 {
		pre.WriteString(fmt.Sprintf("回复长度预算约 %d token。\n", budget))
	}

	payload := map[string]any{"messages": conversation}
	if len(instructions) > 0 {
		payload["instructions"] = instructions
	}
	if toolsOn {
		payload["tools"] = tools
		payload["tool_choice"] = toolChoice
		payload["parallel_tool_calls"] = parallel
	}
	if structured && format != nil {
		payload["response_format"] = format
	}

	suffix := ""
	if toolsOn {
		tc, _ := json.Marshal(toolChoice)
		suffix = fmt.Sprintf("\n现在输出下一条 assistant 回复。tool_choice=%s；parallel_tool_calls=%v。", tc, parallel)
	}

	needsPreamble := toolsOn || structured || len(instructions) > 0
	var original string
	if needsPreamble {
		pb, _ := json.Marshal(payload)
		original = pre.String() + string(pb) + suffix
	} else {
		original = plainText(conversation)
	}
	prompt := original
	truncated := false

	// 超长就逐级压缩（与上游一致的三级策略）
	if len(prompt) > SafeChars {
		compact := compactPayload(payload, 12, 4000, 4000, 40)
		cb, _ := json.Marshal(compact)
		prompt = pre.String() + string(cb) + suffix
		truncated = true
	}
	if len(prompt) > SafeChars {
		compact := compactPayload(payload, 6, 2000, 2000, 20)
		cb, _ := json.Marshal(compact)
		prompt = pre.String() + string(cb) + suffix
		truncated = true
	}
	if len(prompt) > SafeChars {
		prompt = pre.String() + minimalPayload(conversation, toolsOn, tools, toolChoice) + suffix
		truncated = true
	}
	if len(prompt) > MaxChars {
		return nil, fmt.Errorf(
			"这次请求的正文有 %d 个字符，超过豆包单条消息上限 %d 个字符。"+
				"请精简对话历史、缩短系统提示词或减少工具定义后重试", len(prompt), MaxChars)
	}

	// 档位
	effort := effortName(req["reasoning_effort"])
	if effort == "" {
		var r map[string]any
		if raw, ok := req["reasoning"]; ok && json.Unmarshal(raw, &r) == nil && r != nil {
			if v, has := r["effort"]; has {
				effort = effortNameRaw(v)
			}
		}
	}

	stream := false
	if raw, ok := req["stream"]; ok {
		var b bool
		if json.Unmarshal(raw, &b) == nil {
			stream = b
		}
	}

	return &Prepared{
		Model: model, Stream: stream, Effort: effort,
		Prompt: prompt, Truncated: truncated,
		Tools: tools, ToolsOn: toolsOn, ToolChoice: toolChoice,
		Parallel: parallel, Structured: structured, JSONObject: jsonObject,
	}, nil
}

// effortName 从 raw JSON 里取档位名。
func effortName(raw json.RawMessage) string {
	if len(raw) == 0 {
		return ""
	}
	var v any
	if json.Unmarshal(raw, &v) != nil {
		return ""
	}
	return effortNameRaw(v)
}

func effortNameRaw(v any) string {
	switch x := v.(type) {
	case string:
		return strings.TrimSpace(x)
	case float64:
		return EffortNames[int(x)]
	}
	return ""
}

// plainText 把对话拼成纯文本（没有 system、没有工具时的简化路径）。
func plainText(conversation []map[string]any) string {
	var b strings.Builder
	for _, m := range conversation {
		role, _ := m["role"].(string)
		content := textOf(m["content"])
		if content == "" {
			continue
		}
		if role == "user" {
			b.WriteString(content)
			b.WriteString("\n")
		} else {
			b.WriteString(content)
			b.WriteString("\n")
		}
	}
	return b.String()
}

// textOf 从 content 里取纯文本（字符串或 block 数组都认）。
func textOf(v any) string {
	switch c := v.(type) {
	case string:
		return c
	case []any:
		var b strings.Builder
		for _, raw := range c {
			blk, ok := raw.(map[string]any)
			if !ok {
				continue
			}
			if t, ok := blk["text"].(string); ok {
				b.WriteString(t)
			}
		}
		return b.String()
	}
	return ""
}

// compactPayload 压缩历史：只留最近 N 条、每条截断、工具只留前 M 个。
func compactPayload(payload map[string]any, historyLimit, msgLimit, instLimit, toolLimit int) map[string]any {
	out := map[string]any{}

	if msgs, ok := payload["messages"].([]map[string]any); ok {
		start := 0
		if len(msgs) > historyLimit {
			start = len(msgs) - historyLimit
		}
		kept := make([]map[string]any, 0, len(msgs)-start)
		for _, m := range msgs[start:] {
			c := map[string]any{
				"role":    m["role"],
				"content": sliceStr(textOf(m["content"]), msgLimit),
			}
			if v, has := m["tool_calls"]; has {
				c["tool_calls"] = v
			}
			if v, has := m["tool_call_id"]; has {
				c["tool_call_id"] = v
			}
			kept = append(kept, c)
		}
		out["messages"] = kept
	}

	if insts, ok := payload["instructions"].([]map[string]any); ok {
		kept := make([]map[string]any, 0, len(insts))
		for _, ins := range insts {
			kept = append(kept, map[string]any{
				"role":    ins["role"],
				"content": sliceStr(textOf(ins["content"]), instLimit),
			})
		}
		out["instructions"] = kept
	}

	if tools, ok := payload["tools"].([]map[string]any); ok {
		kept := make([]map[string]any, 0, toolLimit)
		for i := 0; i < len(tools) && i < toolLimit; i++ {
			fn, _ := tools[i]["function"].(map[string]any)
			if fn == nil {
				continue
			}
			name, _ := fn["name"].(string)
			// 参数只留属性名与类型，去掉 description（占位最多）
			compactProps := map[string]any{}
			if params, ok := fn["parameters"].(map[string]any); ok {
				if props, ok := params["properties"].(map[string]any); ok {
					n := 0
					for k, raw := range props {
						if n >= 12 {
							break
						}
						t := "string"
						if pm, ok := raw.(map[string]any); ok {
							if s, ok := pm["type"].(string); ok {
								t = s
							}
						}
						compactProps[k] = map[string]any{"type": t}
						n++
					}
				}
			}
			kept = append(kept, map[string]any{
				"type": "function",
				"function": map[string]any{
					"name":       name,
					"parameters": map[string]any{"type": "object", "properties": compactProps},
				},
			})
		}
		out["tools"] = kept
		if v, has := payload["tool_choice"]; has {
			out["tool_choice"] = v
		}
	}
	return out
}

// minimalPayload 是最后一级兜底：只留最后一条消息 + 工具名列表。
func minimalPayload(conversation []map[string]any, toolsOn bool, tools []map[string]any, toolChoice any) string {
	last := map[string]any{"role": "user", "content": ""}
	if len(conversation) > 0 {
		m := conversation[len(conversation)-1]
		last = map[string]any{
			"role":    m["role"],
			"content": sliceStr(textOf(m["content"]), 2000),
		}
	}
	payload := map[string]any{"messages": []map[string]any{last}}
	if toolsOn {
		names := make([]map[string]any, 0, 20)
		for i := 0; i < len(tools) && i < 20; i++ {
			fn, _ := tools[i]["function"].(map[string]any)
			if fn == nil {
				continue
			}
			name, _ := fn["name"].(string)
			names = append(names, map[string]any{"name": name})
		}
		payload["tools"] = names
		payload["tool_choice"] = toolChoice
	}
	b, _ := json.Marshal(payload)
	return string(b)
}

func sliceStr(s string, max int) string {
	if len(s) <= max {
		return s
	}
	return s[:max]
}

// newUUID 生成一个随机 UUID v4 字符串。
func newUUID() string {
	var b [16]byte
	_, _ = rand.Read(b[:])
	b[6] = (b[6] & 0x0f) | 0x40
	b[8] = (b[8] & 0x3f) | 0x80
	s := hex.EncodeToString(b[:])
	return s[0:8] + "-" + s[8:12] + "-" + s[12:16] + "-" + s[16:20] + "-" + s[20:32]
}
