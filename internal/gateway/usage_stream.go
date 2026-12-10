// 本文件是「用量统计」的提取层：只负责从上游响应里把 token 数抠出来，
// 并把字节流原样转发给客户端（流式时边转边抽，不缓存整条响应）。
//
// 支持三种来源：
//   - OpenAI 非流式 JSON：body.usage.prompt_tokens / completion_tokens
//   - OpenAI 流式 SSE：最后一帧 data 里的 usage（需要请求带 stream_options.include_usage，
//     见 withStreamUsage 与 workbuddy.ForceStream）
//   - Anthropic 流式 SSE：message_start 的 message.usage（输入）+
//     message_delta 的 usage（输出，Anthropic 这里给的是累计值，直接覆盖）
//
// 拿不到就返回 0，调用方照样记请求数。
package gateway

import (
	"bytes"
	"encoding/json"
	"log"
	"strings"
	"time"

	"allin/internal/provider"
)

// usageTokens 是一次响应里的 token 用量与积分消耗。
type usageTokens struct {
	In    int
	Out   int
	Total int
	// Credit 是上游返回的本次消耗积分（WorkBuddy 会带这个字段，如 0.02）。
	// 用来做「哪个账号花了多少积分」的统计 —— 用户反馈积分莫名消失时，
	// 这是唯一能自证清白的证据来源。
	Credit float64

	// 缓存用量。三个 has 标记区分「明确 0」与「上游没给」——
	// 前者是有意义的结论（确实没命中），后者只能显示「—」。
	CacheRead     int64
	CacheWrite    int64
	hasCacheRead  bool
	hasCacheWrite bool

	// hasUsage 表示上游真的发过 usage 对象。缺失 usage 时不能当成
	// 「已知 0 token、费用 0 元」——那会把未上报显示成确定没花钱。
	hasUsage bool
}

// HasUsageInfo 返回上游是否上报过 usage。
func (u usageTokens) HasUsageInfo() bool { return u.hasUsage }

// add 把另一来源并入（同一项取较大值，兼容「部分帧只给增量」的上游）。
func (u *usageTokens) add(o usageTokens) {
	if o.In > u.In {
		u.In = o.In
	}
	if o.Out > u.Out {
		u.Out = o.Out
	}
	if o.Total > u.Total {
		u.Total = o.Total
	}
	// 积分是累计值，取最大（同一响应里可能多帧重复给）
	if o.Credit > u.Credit {
		u.Credit = o.Credit
	}
	// 缓存量同样是累计值：多帧重复给时取最大，
	// 但只有真的给过才算「知道」（has 标记不能让 0 覆盖掉 true）。
	if o.hasCacheRead {
		if !u.hasCacheRead || o.CacheRead > u.CacheRead {
			u.CacheRead = o.CacheRead
		}
		u.hasCacheRead = true
	}
	if o.hasCacheWrite {
		if !u.hasCacheWrite || o.CacheWrite > u.CacheWrite {
			u.CacheWrite = o.CacheWrite
		}
		u.hasCacheWrite = true
	}
	if o.hasUsage {
		u.hasUsage = true
	}
}

// empty 判断是否什么都没抽到。
func (u usageTokens) empty() bool { return u.In == 0 && u.Out == 0 && u.Total == 0 }

// counts 转成落账用的计数；上游只给 total 时按输出算（DeepSeek 网页版就是这样）。
func (u usageTokens) counts() usageCounts {
	c := usageCounts{InTokens: u.In, OutTokens: u.Out}
	if c.InTokens == 0 && c.OutTokens == 0 && u.Total > 0 {
		c.OutTokens = u.Total
	}
	return c
}

// usageFromJSON 从一段非流式响应体里抽 usage（OpenAI 与 Anthropic 两种字段名都认）。
func usageFromJSON(raw []byte) usageTokens {
	var env struct {
		Usage *struct {
			PromptTokens     int     `json:"prompt_tokens"`
			CompletionTokens int     `json:"completion_tokens"`
			TotalTokens      int     `json:"total_tokens"`
			InputTokens      int     `json:"input_tokens"`
			OutputTokens     int     `json:"output_tokens"`
			Credit           float64 `json:"credit"`
		} `json:"usage"`
		// Anthropic 的整条响应：usage 直接在顶层，偶尔也会被包在 message 里
		Message *struct {
			Usage *struct {
				InputTokens  int `json:"input_tokens"`
				OutputTokens int `json:"output_tokens"`
			} `json:"usage"`
		} `json:"message"`
	}
	if json.Unmarshal(raw, &env) != nil {
		return usageTokens{}
	}
	var u usageTokens
	if env.Usage != nil {
		u = usageTokens{
			In:       firstNonZero(env.Usage.PromptTokens, env.Usage.InputTokens),
			Out:      firstNonZero(env.Usage.CompletionTokens, env.Usage.OutputTokens),
			Total:    env.Usage.TotalTokens,
			Credit:   env.Usage.Credit,
			hasUsage: true,
		}
	}
	if env.Message != nil && env.Message.Usage != nil {
		u.add(usageTokens{In: env.Message.Usage.InputTokens, Out: env.Message.Usage.OutputTokens, hasUsage: true})
	}
	attachCacheUsage(&u, raw)
	return u
}

// usageFromEvent 从一帧 SSE 的 data 里抽 usage。
//
// OpenAI：usage 出现在最后一帧（include_usage 时是 [DONE] 之前那一帧）。
// Anthropic：message_start 带 message.usage.input_tokens，
// message_delta 带 usage.output_tokens，且都是「到目前为止的累计值」，直接覆盖。
func usageFromEvent(data []byte) usageTokens {
	if len(data) == 0 || data[0] != '{' {
		return usageTokens{}
	}
	var env struct {
		Usage *struct {
			PromptTokens     int     `json:"prompt_tokens"`
			CompletionTokens int     `json:"completion_tokens"`
			TotalTokens      int     `json:"total_tokens"`
			InputTokens      int     `json:"input_tokens"`
			OutputTokens     int     `json:"output_tokens"`
			CacheRead        int     `json:"cache_read_input_tokens"`
			CacheCreation    int     `json:"cache_creation_input_tokens"`
			Credit           float64 `json:"credit"`
		} `json:"usage"`
		Message *struct {
			Usage *struct {
				InputTokens   int `json:"input_tokens"`
				OutputTokens  int `json:"output_tokens"`
				CacheRead     int `json:"cache_read_input_tokens"`
				CacheCreation int `json:"cache_creation_input_tokens"`
			} `json:"usage"`
		} `json:"message"`
	}
	if json.Unmarshal(data, &env) != nil {
		return usageTokens{}
	}
	var u usageTokens
	if env.Usage != nil {
		u = usageTokens{
			In:       firstNonZero(env.Usage.PromptTokens, env.Usage.InputTokens),
			Out:      firstNonZero(env.Usage.CompletionTokens, env.Usage.OutputTokens),
			Total:    env.Usage.TotalTokens,
			Credit:   env.Usage.Credit,
			hasUsage: true,
		}
		if env.Usage.InputTokens > 0 {
			// Anthropic 的 input 不含缓存命中/写入部分，按总量补齐更接近计费口径
			u.In += env.Usage.CacheRead + env.Usage.CacheCreation
		}
	}
	if env.Message != nil && env.Message.Usage != nil {
		in := env.Message.Usage.InputTokens + env.Message.Usage.CacheRead + env.Message.Usage.CacheCreation
		u.add(usageTokens{In: in, Out: env.Message.Usage.OutputTokens, hasUsage: true})
		// Anthropic 形态：缓存量在上面已经加进 In 了，
		// 这里单独记一份原始值，供命中率计算用（分母要按含缓存的口径）。
		if env.Message.Usage.CacheRead > 0 {
			u.CacheRead, u.hasCacheRead = int64(env.Message.Usage.CacheRead), true
		}
		if env.Message.Usage.CacheCreation > 0 {
			u.CacheWrite, u.hasCacheWrite = int64(env.Message.Usage.CacheCreation), true
		}
	}
	// 统一走一遍完整字段表：覆盖 prompt_tokens_details.cached_tokens、
	// prompt_cache_hit_tokens 等 OpenAI 系别名，与上游 CacheUsage 口径一致。
	attachCacheUsage(&u, data)
	return u
}

// firstNonZero 取第一个非零值（OpenAI / Anthropic 字段名混用时兜底）。
func firstNonZero(vals ...int) int {
	for _, v := range vals {
		if v != 0 {
			return v
		}
	}
	return 0
}

// withStreamUsage 给 OpenAI 系的流式请求体补上 stream_options.include_usage=true。
//
// 客户端没要流式、或已经显式关掉了 include_usage，就不动它；
// 上游不认识这个字段会忽略，无害。只改发往上游的请求体，不改客户端看到的响应。
func withStreamUsage(body []byte) []byte {
	var m map[string]json.RawMessage
	if json.Unmarshal(body, &m) != nil {
		return body
	}
	streamRaw, ok := m["stream"]
	if !ok || string(bytes.TrimSpace(streamRaw)) != "true" {
		return body
	}
	if raw, has := m["stream_options"]; has {
		var opts map[string]json.RawMessage
		if json.Unmarshal(raw, &opts) == nil && len(opts) > 0 {
			if v, hasInc := opts["include_usage"]; hasInc && string(bytes.TrimSpace(v)) == "false" {
				return body // 客户端明确不要，尊重它
			}
			opts["include_usage"] = json.RawMessage(`true`)
			merged, err := json.Marshal(opts)
			if err != nil {
				return body
			}
			m["stream_options"] = merged
		} else {
			m["stream_options"] = json.RawMessage(`{"include_usage":true}`)
		}
	} else {
		m["stream_options"] = json.RawMessage(`{"include_usage":true}`)
	}
	out, err := json.Marshal(m)
	if err != nil {
		return body
	}
	return out
}

// sseInspector 逐块扫 SSE 字节流，只维护「当前这一帧的 data 行」，不缓存正文。
//
// 写往客户端的每一块字节都过一遍 feed，结束时取 result。
// 一帧可能跨多次 read、一次 read 里也可能有多帧，所以按行推进，遇空行结算。
type sseInspector struct {
	line   []byte // 当前未完结的一行
	isData bool
	data   []byte // 当前帧的 data 缓冲（单帧 JSON 很小）
	usage  usageTokens

	// 工具调用完整性跟踪（upstream_failure.go 的 ToolCompletionTracker）。
	//
	// 2026-11-30 补：这个跟踪器之前是死代码。上游流式返回工具调用时，
	// name 可能整段缺失，或者只在某个分片里给一次。缺 name 的调用
	// 客户端根本执行不了，而网关这边**原样转发、毫无提示** ——
	// 用户看到的是「模型说要调工具但什么也没发生」。
	tools       *provider.ToolCompletionTracker
	finish      string
	toolsBroken bool
	// done 表示见过协议终止标记（finish_reason / [DONE] / message_stop /
	// response.completed）。只收到 EOF 不代表完整：上游可能在中途断开。
	done bool
	// failed 表示上游在流中明确发了错误事件（OpenAI error / response.failed）。
	// 这类流即使有终止帧也不能算成功。
	failed bool

	// onFrame 是可选的逐帧回调，用来采集 WorkBuddy 的工具签名。
	// 为 nil 表示不采集（绝大多数请求）。
	onFrame func(data string)

	// loopGuard 可选：检测流式复读熔断。命中后置 tripped，供 flushCopy 提前收尾。
	loopGuard *LoopGuard
	tripped   *loopTrip
}

// enableLoopGuard 开启复读熔断。只在真正的流式透传路径调用。
func (s *sseInspector) enableLoopGuard() {
	s.loopGuard = NewLoopGuard()
}

// isTripped 返回是否命中复读熔断。
func (s *sseInspector) isTripped() bool { return s.tripped != nil }

// feed 处理一块字节。
func (s *sseInspector) feed(chunk []byte) {
	for len(chunk) > 0 {
		i := bytes.IndexByte(chunk, '\n')
		if i < 0 {
			s.line = append(s.line, chunk...)
			return
		}
		s.line = append(s.line, chunk[:i]...)
		s.endLine()
		chunk = chunk[i+1:]
	}
}

// endLine 处理一行完整内容（不含 \n，可能带 \r）。
func (s *sseInspector) endLine() {
	line := bytes.TrimRight(s.line, "\r")
	s.line = s.line[:0]
	if len(line) == 0 {
		s.settle() // 空行 = 一帧结束
		return
	}
	if bytes.HasPrefix(line, []byte("data:")) {
		payload := bytes.TrimSpace(line[len("data:"):])
		if s.isData {
			s.data = append(s.data, '\n') // 多行 data 按 SSE 规范用 \n 拼接
		}
		s.data = append(s.data, payload...)
		s.isData = true
	}
}

// settle 结算一帧。
func (s *sseInspector) settle() {
	if s.isData && len(s.data) > 0 {
		if strings.TrimSpace(string(s.data)) == "[DONE]" {
			s.done = true
		}
		if sseFrameIsError(s.data) {
			s.failed = true
			s.done = true
		}
		// 显式上报全 0 usage 也是「已知」，不能被 empty() 当成没报。
		if u := usageFromEvent(s.data); u.hasUsage || !u.empty() { // [DONE] 之类的非 JSON 会被跳过
			s.usage.add(u)
		}
		s.observeTools(s.data)
		if s.onFrame != nil {
			s.onFrame(string(s.data))
		}
		// 复读熔断：喂入本帧的 thinking/content delta。
		// 命中只置标志，由 flushCopy 在下一个安全点收尾并告知客户端。
		if s.loopGuard != nil && s.tripped == nil {
			think, text := sseDeltaText(s.data)
			if think != "" || text != "" {
				s.tripped = s.loopGuard.Feed(think, text)
			}
		}
	}
	s.data = s.data[:0]
	s.isData = false
}

// sseDeltaText 从一帧 SSE data JSON 里提取 thinking 与 content 增量文本。
// 兼容 OpenAI Chat（choices[].delta）、Anthropic（content_block_delta）、
// Responses（response.output_text.delta）三种。解析失败返回空，不影响转发。
func sseDeltaText(data []byte) (think, text string) {
	var obj map[string]any
	if json.Unmarshal(data, &obj) != nil {
		return "", ""
	}
	// Anthropic: content_block_delta {delta:{type:text_delta|thinking_delta, text|thinking}}
	if typ, _ := obj["type"].(string); typ == "content_block_delta" {
		if d, ok := obj["delta"].(map[string]any); ok {
			dt, _ := d["type"].(string)
			switch dt {
			case "text_delta":
				text, _ = d["text"].(string)
			case "thinking_delta":
				think, _ = d["thinking"].(string)
			}
		}
		return think, text
	}
	// Responses: response.output_text.delta / response.reasoning_text.delta
	if typ, _ := obj["type"].(string); strings.HasPrefix(typ, "response.") && strings.HasSuffix(typ, ".delta") {
		v, _ := obj["delta"].(string)
		if strings.Contains(typ, "reasoning") {
			return v, ""
		}
		return "", v
	}
	// OpenAI Chat: choices[].delta.{reasoning_content|reasoning, content}
	if choices, ok := obj["choices"].([]any); ok {
		for _, c := range choices {
			cm, ok := c.(map[string]any)
			if !ok {
				continue
			}
			d, ok := cm["delta"].(map[string]any)
			if !ok {
				continue
			}
			for _, k := range []string{"reasoning_content", "reasoning", "reasoning_text"} {
				if v, ok := d[k].(string); ok && v != "" {
					think += v
				}
			}
			if v, ok := d["content"].(string); ok {
				text += v
			}
		}
	}
	return think, text
}

// result 返回累计到的 usage（末尾没换行的半帧也结算掉）。
func (s *sseInspector) result() usageTokens {
	if s.isData || len(s.line) > 0 {
		s.endLine()
		s.settle()
	}
	return s.usage
}

// ---------- 请求级记账上下文 ----------

// usageCtx 是一次客户端请求的记账上下文。
//
// 为什么需要它：一条客户端请求在上游可能要换号、换模型、甚至换供应商（fallback.Chain），
// 只按「刚开始选中的那个供应商」记账会把降级后的真实用量记到错的 key 上。
// 所以 record 时可以把真实服务方传进来覆盖默认值。
//
// 每条**上游尝试**记一次；成功的那次带 token，失败的那次只记失败计数。
type usageCtx struct {
	providerID      string
	model           string
	defaultProvider string
	defaultModel    string
	started         time.Time
	done            bool

	// 尝试级失败只更新这三个字段，不封账。整条请求最终失败时才用它
	// 写一条失败记录；如果后面换号成功，成功记录仍然能正常入账。
	lastFailProvider string
	lastFailModel    string
	lastFailStatus   int

	// accountID 是本次实际使用的账号，用于按账号统计积分消耗。
	// 用户反馈「积分莫名少了」时，只能靠这个数据自证。
	accountID string
	// clientGone 表示本次请求因客户端主动断开而结束。
	// 它既不是成功，也不该算上游失败：账本单独记「取消」。
	clientGone bool
	// keyID 是本次请求使用的客户端 API Key（主口令为空）。
	// 成功请求结束后按 in+out 累加到该 key 的配额用量。
	keyID string
	// keyReservation 是准入时原子预留的配额；estimatedTokens 是预留依据。
	// 上游没给 usage 时按预估结算，不能把未知用量当成免费。
	keyReservation  *keyUsageReservation
	estimatedTokens int64
	// stream 表示客户端是否要求流式；status 是上游最终状态码（0=未知）。
	// 两者只用于用量账本的维度统计。
	stream bool
	status int
	// creditStats 表示是否记账号级积分统计（面板可关）。
	creditStats bool

	// onLoad 把本次真实 token 消耗喂给选号调度器。
	// 为 nil 表示不参与（例如单测或非账号池路径）。
	//
	// 为什么放在记账点：这里是唯一拿到「本次到底花了多少 token」的地方。
	// 选号调度器按它打分，才能把重活摊开 —— 只按请求次数轮转是轻重大小不分的。
	onLoad func(tokens float64)

	// onCacheRate 把本次命中情况喂给账号池，供保底判断参考。
	onCacheRate func(cacheRead, prompt int64, known bool)

	// onSpeed 把本次生成速度喂给账号池，供「快号优先」排序使用。
	onSpeed func(providerID, accountID string, tokens int, elapsed time.Duration)

	// latencyMS 记录本次上游耗时，写进逐请求明细。
	latencyMS int64

	// traeToken / traeSession 供 Trae 的会话账单结算使用。
	// 账单接口要 Cloud-IDE-JWT + session_id 才能查。
	// 只在 Trae 路径上赋值，其它供应商留空。
	traeToken   string
	traeSession string

	// onSpent 把本次估算的积分消耗喂给账号池，用于在两次余额轮询之间
	// 维护一个「已花掉多少」的估计值。
	//
	// 为什么需要：上游聊天响应不返回 credit 字段（实测确认），
	// 余额只能靠后台轮询拿，而轮询串行且会超时，实测出现过 3 小时
	// 没有新余额的空窗。那段时间保底判断读的是冻住的旧值，
	// 于是「门槛 50」在十几次请求内就被烧穿。
	onSpent func(credit float64)
}

// spentCredit 返回一次请求消耗的积分。
//
// 优先用上游返回的真实 credit；上游不给才按 token 估算。
//
// 2026-12-02 实测修正：此前源码注释写着「上游不返回 credit」，
// 但抓到的真实 WorkBuddy 流里 usage.credit 一直是 0.02，
// 连着 7 次请求全部稳定返回。所以真实值是可用的，估算只是兜底。
//
// 实测对照（同模型同长度，7 次请求）：
//
//	in=945~949 out=6~40  credit=0.0200 恒定
//	按 token 反推：每千 token 约 0.0203 分
//
// 注意 credit 是「按次取整」的：in 从 945 涨到 949、out 从 6 涨到 40，
// credit 都还是 0.02 —— 说明上游对短请求按最低档计费，
// 此时用 token 估算反而会高估。这就是必须优先用真实值的原因。
func spentCredit(u usageTokens) float64 {
	if u.Credit > 0 {
		return u.Credit
	}
	return estimateCreditSpent(u)
}

// estimateCreditSpent 把一次请求的 token 用量折算成积分消耗。
//
// 只在上游没给 credit 时用作兜底。系数来源：
//
//	① 2026-12-02 抓到的真实 credit 反推：每千 token 约 0.0203 分
//	② account-usage.json 反推 11 个账号：min 0.0114 / 中位 0.0276 / max 0.0583
//
// ① 是同一批请求的直接对照，更可信，所以取 0.02。
// ② 的离散度大，是因为 inTokens 含缓存命中部分，而命中部分几乎不计费；
// 上游不逐次报缓存量时无法区分，所以给一个居中的值即可。
func estimateCreditSpent(u usageTokens) float64 {
	total := u.In + u.Out
	if total <= 0 {
		return 0
	}
	return float64(total) / 1000.0 * creditPerKToken
}

// creditPerKToken 是「每千 token 折算多少积分」的估算系数（仅兜底用）。
// 取值依据见 estimateCreditSpent 的注释。
const creditPerKToken = 0.02

// usageFromSSEBytes 从一整段 SSE 文本里抽出 usage。
//
// 用在「非流式客户端、上游却回 SSE」的路径上（WorkBuddy 强制流式）。
// 直接对整段字节跑一遍 sseInspector，与流式路径共用同一套帧切分逻辑，
// 避免两处各写一份解析、日后改一处漏一处。
func usageFromSSEBytes(raw []byte) usageTokens {
	if len(raw) == 0 {
		return usageTokens{}
	}
	// 快速排除：真正的 JSON 响应体开头就是 '{'，没有 "data:" 前缀，
	// 这类交给 usageFromJSON，不必扫帧。
	if raw[0] == '{' {
		return usageTokens{}
	}
	insp := &sseInspector{}
	insp.feed(raw)
	return insp.result()
}

// newUsageCtx 为一条客户端请求建记账上下文。
//
// origin 是客户端请求里声明的模型（例如 workbuddy/glm-5.3），
// 会作为「还没走到 relay 就失败」时的兜底 key。
func newUsageCtx(origin string) *usageCtx {
	pid, model := splitModelKey(origin)
	return &usageCtx{
		providerID:      pid,
		model:           model,
		defaultProvider: pid,
		defaultModel:    model,
		started:         time.Now(),
	}
}

// splitModelKey 把「供应商/模型」拆成两段；模型名里允许再出现 /。
func splitModelKey(key string) (string, string) {
	i := strings.Index(key, "/")
	if i < 0 {
		return "", key
	}
	return key[:i], key[i+1:]
}

// record 记一次上游尝试的最终结果。providerID/model 传空则用默认值。
//
// 同一 ctx 只允许记一次（先到先得），避免 relayXxx 里多处收尾重复记账。
func (c *usageCtx) record(usageProvider, usageModel string, ok bool, u usageTokens) {
	if c == nil || c.done {
		return
	}
	c.done = true
	if usageProvider == "" {
		usageProvider = c.defaultProvider
	}
	if usageModel == "" {
		usageModel = c.defaultModel
	}
	if c.clientGone {
		// 客户端取消：计入请求数，但不计入失败（不是上游或网关的错）。
		addUsageCanceled(usageProvider, usageModel)
	} else {
		recordUsageStat(usageProvider, usageModel, ok, u.counts())
	}
	status := c.status
	if status == 0 && ok {
		status = 200
	}
	if status == 0 && c.lastFailStatus != 0 {
		status = c.lastFailStatus
	}
	at := time.Now().UnixMilli()
	start := c.started.UnixMilli()
	if start <= 0 || start > at {
		start = at
	}
	lat := c.latencyMS
	if lat <= 0 {
		lat = at - start
	}
	cost, priced := 0.0, false
	if u.HasUsageInfo() {
		cost, priced = estimateCostYuan(usageModel, u.In, u.Out, u.CacheRead, u.HasCacheInfo(), time.UnixMilli(at))
	}
	recordUsageEvent(usageEvent{
		At: at, Start: start,
		Provider: usageProvider, Account: c.accountID, Model: usageModel,
		KeyID: c.keyID, OK: ok, Status: status, ClientGone: c.clientGone,
		In: u.In, Out: u.Out, UsageKnown: u.HasUsageInfo(),
		CacheRead: u.CacheRead, CacheWrite: u.CacheWrite, CacheKnown: u.HasCacheInfo(),
		Credit: u.Credit, CostYuan: cost, CostKnown: priced, LatencyMS: lat, Stream: c.stream,
	})
	if c.keyID != "" {
		// 配额按「输入 + 输出」计；失败请求不扣，避免上游抖动把额度烧光。
		// 上游没报 usage 时按请求预估结算 —— 未知用量不能当成免费。
		if ok {
			tokens := int64(u.In + u.Out)
			if !u.HasUsageInfo() || tokens <= 0 {
				tokens = c.estimatedTokens
				if tokens <= 0 {
					tokens = 1
				}
			}
			c.settleKeyUsage(true, tokens)
		} else {
			c.settleKeyUsage(false, 0)
		}
	}
	if c.creditStats && c.accountID != "" {
		// 客户端取消不算失败：ok 传 true 只避免 Errors+1。
		recordAccountUsage(usageProvider, c.accountID, ok || c.clientGone, u)
	}
	// 缓存命中写进日志：这是判断「省积分改动有没有效果」最直接的证据。
	// 只在成功且上游报过缓存字段时打，避免刷无意义的行。
	if ok && u.HasCacheInfo() {
		rate, known := u.CacheHitRate()
		if known {
			log.Printf("[CACHE] acct=%s in=%d cached=%d write=%d hit=%.1f%%",
				c.accountID, u.In, u.CacheRead, u.CacheWrite, rate*100)
			// 喂给保底判断：命中率高时不该为了保余额而换号，
			// 换号等于把整段输入从 10% 计价变全价。
			if c.onCacheRate != nil {
				c.onCacheRate(u.CacheRead, int64(u.In), true)
			}
		}
	}

	// 生成速度：成功且确有输出时采样。非流式请求的 elapsed 里包含首字等待，
	// 比真实吐字速度略低，但有 50 token 的样本门槛兜底，只影响排序不影响正确性。
	if ok && c.onSpeed != nil && u.Out >= 50 && c.accountID != "" {
		c.onSpeed(usageProvider, c.accountID, u.Out, time.Since(c.started))
	}

	// 把真实 token 数喂给选号调度器。
	// 失败也要报（传 0），否则在途名额不释放，那个号会被永久低估。
	if c.onLoad != nil {
		if ok {
			c.onLoad(float64(u.In + u.Out))
		} else {
			c.onLoad(0)
		}
	}

	// 本次消耗：优先上游真实 credit，没有才按 token 估算。
	est := spentCredit(u)

	// 把本次消耗折算成积分记进余额估算。
	// 只在成功且真的产生了 token 时记：失败请求不扣额度。
	if ok && c.onSpent != nil && est > 0 {
		c.onSpent(est)
		// 常规观测：每请求一行，用于核对「估算消耗」与「余额下降」是否吻合。
		log.Printf("[SPENT] acct=%s in=%d out=%d credit=%.4f 分%s", c.accountID, u.In, u.Out, est, creditSource(u))
	}

	// 逐请求明细：每次请求都记一行（含失败），方便一条条对账。
	// 与上面的累计统计并存，两者用途不同：
	//   累计 → 「这个号总共花了多少」
	//   明细 → 「刚才那一次花了多少」
	row := RequestLogRow{
		Provider:   usageProvider,
		Account:    c.accountID,
		Model:      usageModel,
		OK:         ok,
		ClientGone: c.clientGone,
		In:        u.In,
		Out:       u.Out,
		CacheRead: u.CacheRead,
		Credit:    u.Credit,
		EstCredit: round4(est),
		LatencyMS: c.latencyMS,
	}
	if u.HasCacheInfo() {
		row.CacheKnown = true
		if rate, known := u.CacheHitRate(); known {
			row.HitRate = round4(rate)
		}
	}
	recordRequestLog(row)
}

// settleKeyUsage 结算准入时预留的配额。
//
// 成功时把预留换成实际（或预估）用量；失败只释放预留，不扣额度。
// 没有预留的路径（测试等）退回直接记账。
func (c *usageCtx) settleKeyUsage(ok bool, tokens int64) {
	if c == nil || c.keyID == "" {
		return
	}
	if c.keyReservation != nil {
		if ok {
			c.keyReservation.settle(tokens)
		} else {
			c.keyReservation.cancel()
		}
		c.keyReservation = nil
		return
	}
	if ok {
		recordKeyUsage(c.keyID, tokens)
	}
}

// releaseKeyReservation 在请求结束仍未结算时释放预留（defer 用）。
func (c *usageCtx) releaseKeyReservation() {
	if c != nil && c.keyReservation != nil {
		c.keyReservation.cancel()
		c.keyReservation = nil
	}
}

// noteAttemptFailure 只记录「这一轮上游失败了」，不封账。
// 换号成功时后续 record 仍会正常写一条成功记录；整条请求耗尽时
// fail() 会使用这里保存的最后一个失败目标。
func (c *usageCtx) noteAttemptFailure(providerID, model string, status int) {
	if c == nil || c.done {
		return
	}
	c.lastFailProvider = providerID
	c.lastFailModel = model
	c.lastFailStatus = status
}

// fail 记一次最终失败（没有 token）。providerID/model 传空则用最近一次
// 尝试失败的记录或默认值。
func (c *usageCtx) fail(usageProviderAndModel ...string) {
	var p, m string
	if len(usageProviderAndModel) >= 2 {
		p, m = usageProviderAndModel[0], usageProviderAndModel[1]
	} else if c != nil {
		p, m = c.lastFailProvider, c.lastFailModel
	}
	c.record(p, m, false, usageTokens{})
}

// sseFrameIsError 判断一帧是否是协议层错误事件。
//
// OpenAI Chat：{"error":{...}}；Responses：type=response.failed / error；
// Anthropic：type=error。收到这些帧时，后面的 EOF 不能当成功。
func sseFrameIsError(data []byte) bool {
	var probe struct {
		Type  string          `json:"type"`
		Error json.RawMessage `json:"error"`
	}
	if json.Unmarshal(data, &probe) != nil {
		return false
	}
	if len(probe.Error) > 0 && string(probe.Error) != "null" {
		return true
	}
	switch probe.Type {
	case "error", "response.failed", "response.error":
		return true
	}
	return false
}

// observeTools 从一帧里收集工具调用分片与 finish_reason。
func (s *sseInspector) observeTools(data []byte) {
	var ch struct {
		// Anthropic 的结束标记：message_stop 事件，或 message_delta 里的 stop_reason。
		Type  string `json:"type"`
		Delta struct {
			StopReason string `json:"stop_reason"`
		} `json:"delta"`
		Choices []struct {
			Delta struct {
				ToolCalls []any `json:"tool_calls"`
			} `json:"delta"`
			FinishReason string `json:"finish_reason"`
		} `json:"choices"`
	}
	if json.Unmarshal(data, &ch) != nil {
		return
	}
	if ch.Type == "message_stop" || (ch.Type == "message_delta" && ch.Delta.StopReason != "") {
		s.done = true
	}
	// Responses API 的合法终态：completed / incomplete 都是「上游已结束」；
	// failed / error 是业务失败，必须记失败而不是截断成功。
	switch ch.Type {
	case "response.completed", "response.incomplete":
		s.done = true
	case "response.failed", "response.error":
		s.done = true
		s.failed = true
	}
	for _, c := range ch.Choices {
		if len(c.Delta.ToolCalls) > 0 {
			if s.tools == nil {
				s.tools = provider.NewToolCompletionTracker()
			}
			if !s.tools.Observe(c.Delta.ToolCalls) {
				s.toolsBroken = true
			}
		}
		if c.FinishReason != "" {
			s.finish = c.FinishReason
			s.done = true
		}
	}
}

// toolProblem 返回工具调用的问题描述（空表示没问题）。
//
// 只在「真的出现过工具调用」时才判断 —— 普通对话不该被这条规则误伤。
func (s *sseInspector) toolProblem() string {
	if s.toolsBroken {
		return "工具调用分片形状异常（不是对象或索引过多）"
	}
	if s.tools == nil {
		return ""
	}
	if !s.tools.Valid(s.finish) {
		return "上游工具调用不完整（有调用缺函数名），客户端可能无法执行"
	}
	return ""
}

// creditSource 返回这次消耗数字的来源，供日志区分「真实」与「估算」。
func creditSource(u usageTokens) string {
	if u.Credit > 0 {
		return ""
	}
	return "（估算）"
}

// settlementKey 返回结算用的会话键。
//
// 键里必须带账号，否则同一段对话换号后会拿上一个号的账单做基线，
// 增量算出来必然对不上，白标记一次 unsafe。
func (u *usageCtx) settlementKey() string {
	if u == nil || u.traeSession == "" || u.accountID == "" {
		return ""
	}
	return u.accountID + ":" + u.traeSession
}
