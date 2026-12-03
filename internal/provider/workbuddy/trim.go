package workbuddy

import (
	"encoding/json"
	"fmt"
	"sort"
	"strings"
)

// 上下文窗口裁剪。
//
// 上游限制：prompt 总量上限 1,048,576 tokens。
// 超了直接返回：
//
//	{"code":11115,"msg":"prompt is too long: 1202122 tokens > 1048576 maximum"}
//
// Agent 会话（尤其 Eta 这种）很容易积累到几千条消息、几十个工具，几轮之后就会撞墙。
// 网关应该主动裁剪，而不是把错误抛给客户端——用户看到的只是「参数无效」。
//
// 裁剪策略：
//  1. 永远保留 system 消息（人格/指令，删了行为就变了）
//  2. 永远保留最近 N 条消息（当前任务上下文）
//  3. 从最老的非 system 消息开始丢，直到估算 token 进预算
//  4. tool 消息与它对应的 assistant tool_calls 必须成对处理，
//     孤立的 tool 消息上游会拒（400 tool_call_id 找不到）

const (
	// maxPromptTokens 是裁剪阈值。上游硬上限 1048576，这里留约 10% 余量取 950k。
	//
	// 为什么不更保守：用户明确要求「别裁太狠，跟上上游上限差不多就行」。
	// 裁得越狠，模型越容易忘掉前面交代的东西（表现为「变笨」），
	// 而且长上下文通常命中 prompt cache，实际花费远低于名义 token 数。
	//
	// 为什么不贴着 1048576：估算用 char/2 + 工具单独系数，本身有误差，
	// 留 10% 缓冲避免因低估而被上游 400 拒。
	// 真被拒也有兜底：server.go 里会按 2/3 逐轮收紧预算重发。
	maxPromptTokens = 950_000
	// hardPromptCeiling 是上游真实硬上限（1048576）。
	// 用户把预算调得再高，也不能超过它 —— 超了上游直接 400。
	// 留 2% 余量（约 20971 token）给估算误差。
	hardPromptCeiling = 1_028_000
	// maxTruncateRounds 是「丢整条」之前最多做几轮渐进截断。
	maxTruncateRounds = 30
	// minTruncatableChars 低于这个长度的消息不值得截断。
	minTruncatableChars = 400
	// minKeepMessages 是无论怎么裁都要保留的最近消息条数。
	// 20 条对长对话偏少，会让刚发生的几轮之外全被切掉；
	// 提到 40 条，配合更高的阈值，尽量少动上下文。
	minKeepMessages = 40
	// maxAnchorMessages 是开头锚点最多保留几条用户消息。
	// 太少记不住任务目标，太多会挤掉近期上下文。
	maxAnchorMessages = 6
	// charsPerToken 仅用于「把 token 预算折成字符预算」这类粗略换算。
	// 真正算 token 用 estimateTextTokens（区分中日韩与其余字符）。
	// 原来取 3，实测会低估：agent 场景里大量是 JSON、工具调用等低信息密度文本，
	// 真实 token 数明显高于 char/3。取 2 更接近实际，且偏保守。
	charsPerToken = 2
	// toolsCharsPerToken 是工具 schema 的换算系数。
	// 工具描述里每个参数名、类型、enum 都要单独成 token，比普通文本更密，
	// 用更小的分母换算，等于给工具更高权重。
	toolsCharsPerToken = 1
)

// TrimResult 是裁剪结果。
type TrimResult struct {
	Body      []byte
	Dropped   int // 丢掉的消息条数
	Estimated int // 裁剪后的估算 token
	Trimmed   bool

	// Before 是裁剪前的估算 token，Before-BP 就是这次裁剪省下的量。
	// 之所以要记它：用户问「积分为什么这么高」时，
	// 「裁剪到底省了多少」是必须能回答的问题 —— 之前完全看不到。
	Before int
}

// TrimContext 检查并裁剪请求体里的 messages，使其不超过上游上下文上限。
// TrimContext 用默认阈值裁剪（等价于 TrimContextTo(body, 0)）。
func TrimContext(body []byte) (*TrimResult, error) {
	return TrimContextTo(body, 0)
}

// TrimContextTo 把请求裁剪到指定 token 预算内。budget<=0 用默认阈值。
//
// 渐进式设计：网关第一次按「默认阈值」裁，如果上游仍然嫌大，
// 由调用方用更小的 budget 再来一次。这样：
//   - 大多数请求只裁一次，代价最小
//   - 图片、长文本不会被无谓地砍掉
//   - 只有真正超限时才逐级收紧
func TrimContextTo(body []byte, budget int) (*TrimResult, error) {
	// limit 是本次允许的最大 prompt token。
	//
	// 之前只写 `if budget > 0 && budget < limit`，导致预算**只能调低不能调高** ——
	// 面板上选 150 万完全无效，实际天花板永远是 maxPromptTokens(95 万)。
	// 用户反馈「上下文好像只有 300k」就是这个的直接表现。
	//
	// 现在：预算 > 0 就以它为准，但**始终夹到上游硬上限**（1048576），
	// 超了必被上游 400 拒，留 2% 余量给估算误差。
	limit := maxPromptTokens
	if budget > 0 {
		limit = budget
		if limit > hardPromptCeiling {
			limit = hardPromptCeiling
		}
	}
	var m map[string]json.RawMessage
	if err := json.Unmarshal(body, &m); err != nil {
		return nil, err
	}
	raw, ok := m["messages"]
	if !ok {
		return &TrimResult{Body: body}, nil
	}
	var msgs []json.RawMessage
	if err := json.Unmarshal(raw, &msgs); err != nil {
		return &TrimResult{Body: body}, nil
	}

	// 估算整体 token：消息与工具分开算，工具用更小的分母（权重更高）
	// 逐条按 CJK 规则估算，工具 schema 用更小分母（权重更高）
	msgTokens := 0
	for _, msg := range msgs {
		msgTokens += estimateRawTokens(msg)
	}
	toolsChars := 0
	if t, ok := m["tools"]; ok {
		toolsChars = len(t)
	}
	// Anthropic 形态：system 是顶层独立字段，不在 messages 里。
	// 必须单独计入总量，否则「顶层 system 巨大 + messages 不多」的请求
	// 会被判成没超预算，原样发给上游后照样被拒。
	topSystemTokens := 0
	if sys, has := m["system"]; has {
		topSystemTokens = estimateRawTokens(sys)
	}
	// anth 决定后面用哪套工具配对与角色规则：
	//   OpenAI     assistant.tool_calls[]      ↔ tool.tool_call_id
	//   Anthropic  assistant.content[tool_use] ↔ user.content[tool_result]
	anth := isAnthropicMessages(msgs) || topSystemTokens > 0
	est := msgTokens + toolsChars/toolsCharsPerToken + topSystemTokens
	if est <= limit {
		return &TrimResult{Body: body, Estimated: est, Before: est}, nil
	}

	// 需要裁剪：先分离 system 与其余
	var systems []json.RawMessage
	var rest []json.RawMessage
	for _, msg := range msgs {
		var head struct {
			Role string `json:"role"`
		}
		_ = json.Unmarshal(msg, &head)
		if head.Role == "system" || head.Role == "developer" {
			systems = append(systems, msg)
		} else {
			rest = append(rest, msg)
		}
	}

	sysChars := 0
	for _, s := range systems {
		sysChars += len(s)
	}
	// toolsChars 在上面整体估算时已取过，这里复用
	budgetChars := (limit - 50_000) * charsPerToken // 再留 5万 token 给输出
	// 工具按更高权重折算成等效字符数，从预算里扣掉
	availChars := budgetChars - sysChars - topSystemTokens*charsPerToken - toolsChars*charsPerToken/toolsCharsPerToken

	// 先取「开头锚点」：最早的若干条用户消息。
	//
	// 为什么要有这个：只保留最近 N 条会让模型「变笨」——用户一开始交代的
	// 目标、路径、约束全在被丢掉的部分里，模型只看得到最近几轮，
	// 表现就是记不住前面说过什么。保留开头能把这个锚留住。
	var anchors []json.RawMessage
	anchorChars := 0
	anchorBudget := availChars / 5 // 最多 1/5 预算给开头，不能挤掉近期上下文
	for _, msg := range rest {
		if len(anchors) >= maxAnchorMessages || anchorChars+len(msg) > anchorBudget {
			break
		}
		var head struct {
			Role string `json:"role"`
		}
		_ = json.Unmarshal(msg, &head)
		// 锚点只保留用户消息与非空 assistant 文本，跳过工具调用链
		if head.Role != "user" {
			continue
		}
		anchors = append(anchors, msg)
		anchorChars += len(msg)
	}

	// 先挑出「必须保留」的消息：
	//   1. 含图片的消息 —— 用户发图就是要模型看图，裁掉等于答非所问
	//   2. 最新一条 user —— 这是本次请求的核心问题
	//
	// 它们即使超预算也要保留；否则裁到最后模型连问题都看不到。
	mandatory := make(map[int]bool)
	latestUser := -1
	for i := len(rest) - 1; i >= 0; i-- {
		var head struct {
			Role    string          `json:"role"`
			Content json.RawMessage `json:"content"`
		}
		if json.Unmarshal(rest[i], &head) != nil {
			continue
		}
		if head.Role == "user" && latestUser < 0 {
			latestUser = i
		}
		if hasImageContent(head.Content) {
			mandatory[i] = true
		}
	}
	if latestUser >= 0 {
		mandatory[latestUser] = true
	}

	// 再从尾部往前累加，能放下多少就保留多少；强制保留的忽略预算
	var keptIdx []int
	acc := anchorChars
	for i := len(rest) - 1; i >= 0; i-- {
		n := len(rest[i])
		// 已被锚点选中的消息不重复放
		if i < len(anchors) {
			break
		}
		if !mandatory[i] && acc+n > availChars && len(keptIdx) >= minKeepMessages {
			break
		}
		keptIdx = append(keptIdx, i)
		acc += n
	}
	// 把强制保留但没被窗口圈进来的消息补上
	inWindow := make(map[int]bool, len(keptIdx))
	for _, i := range keptIdx {
		inWindow[i] = true
	}
	for i := range mandatory {
		if !inWindow[i] && (len(anchors) == 0 || i >= len(anchors)) {
			keptIdx = append(keptIdx, i)
			acc += len(rest[i])
		}
	}
	sort.Sort(sort.IntSlice(keptIdx))

	var kept []json.RawMessage
	for _, i := range keptIdx {
		kept = append(kept, rest[i])
	}

	// 锚点与近期窗口之间若确有消息被丢掉，插一条提示，
	// 让模型知道中间有缺失，而不是以为上下文是连续的。
	droppedBetween := len(rest) - len(anchors) - len(kept)
	var bridge []json.RawMessage
	if droppedBetween > 0 && len(anchors) > 0 && len(kept) > 0 {
		note := map[string]any{
			"role": "user",
			"content": fmt.Sprintf("[网关提示] 为节省上下文，中间的 %d 条历史已省略。"+
				"如需依据更早的细节，请重新说明。", droppedBetween),
		}
		if nb, err := json.Marshal(note); err == nil {
			bridge = append(bridge, nb)
		}
	}

	// 合并顺序：开头锚点 → 省略提示 → 最近窗口
	kept = append(append(append([]json.RawMessage{}, anchors...), bridge...), kept...)

	// 修复 tool 配对。
	//
	// 上游对这块极严，配不上就直接 400 code=11148：
	//   "tool calls and tool results do not match"
	//
	// 裁剪会从两个方向破坏配对：
	//   1) assistant(tool_calls) 被保留，但它后面的 tool 结果被切掉
	//   2) tool 结果被保留，但前面的 assistant(tool_calls) 被切掉
	//   3) 锚点与近期窗口拼接处，一组调用被拦腰截断
	//
	// 统一处理：遍历一遍，只保留「调用与结果双双存在」的完整组。
	// 任何残缺的 tool 消息或悬空的 tool_calls 一律清理掉。
	kept = sanitizeToolPairs(kept)
	// Anthropic 要求 user / assistant 严格交替，且第一条不能是 assistant。
	// 裁剪按条丢弃，很容易造出「连续两条 user」或「开头是 assistant」，
	// 上游直接 400（roles must alternate）。这里做最小修复。
	if anth {
		kept = fixAnthropicAlternation(kept)
	}

	// 单条巨型消息兜底。
	//
	// 按条数裁剪挡不住「一条消息就几十万字」的情况：agent 把整个文件、
	// 整页日志塞进一条 user/tool 消息里很常见。实测出现过单条 1.8MB，
	// 占 90 万 token，裁剪后仍然超限，上游直接 400。
	//
	// 对这类消息做内容截断，保留开头与结尾，中间标注省略长度。
	maxMsgChars := limit * charsPerToken / 2 // 单条最多占一半预算
	for i, raw := range kept {
		if len(raw) <= maxMsgChars {
			continue
		}
		if shrunk, ok := shrinkMessage(raw, maxMsgChars); ok {
			kept[i] = shrunk
		}
	}

	// 渐进截断：仍超预算就反复截断「当前最长的那条可截断文本」。
	//
	// 这是「丢整条」之前的最后一层缓冲。区别很大：
	//   - 截断只丢内容尾部，消息本身还在，模型知道这里发生过什么
	//   - 丢整条会让中间的对话直接消失
	// 所以优先截断，实在不行才丢。
	//
	// system 与含图片的消息不参与截断（前者行为依赖，后者截了就没意义）。
	for round := 0; round < maxTruncateRounds; round++ {
		if trimmedEstimate(kept, toolsChars) <= limit {
			break
		}
		longestIdx, longestLen := -1, 0
		for i, raw := range kept {
			if isProtectedFromTruncate(raw) {
				continue
			}
			n := len(raw)
			if n > longestLen && n > minTruncatableChars {
				longestIdx, longestLen = i, n
			}
		}
		if longestIdx < 0 {
			break
		}
		// 每次砍到当前长度的一半，至少留 64 字符
		target := longestLen / 2
		if shrunk, ok := shrinkMessage(kept[longestIdx], target); ok {
			kept[longestIdx] = shrunk
			continue
		}
		break
	}

	out := append(append([]json.RawMessage{}, systems...), kept...)
	buf, err := json.Marshal(out)
	if err != nil {
		return nil, err
	}
	m["messages"] = buf
	nb, err := json.Marshal(m)
	if err != nil {
		return nil, err
	}

	// 用最终产物重新估算：上面做了配对清理、单条截断、图片限流，
	// 这些都会改变实际体积，沿用裁剪时的 acc 会高估。
	finalMsgs := 0
	for _, raw := range kept {
		finalMsgs += estimateRawTokens(raw)
	}
	est2 := finalMsgs + toolsChars/toolsCharsPerToken
	return &TrimResult{
		Body:      nb,
		Dropped:   len(rest) - len(kept),
		Estimated: est2,
		Before:    est,
		Trimmed:   true,
	}, nil
}

// ContextLimitError 是上游因超长拒绝时的可读提示。
func ContextLimitError(upstreamMsg string) string {
	// 从 "prompt is too long: 1202122 tokens > 1048576 maximum" 里抠数字
	var have, max int
	if _, err := fmt.Sscanf(upstreamMsg, "prompt is too long: %d tokens > %d maximum", &have, &max); err == nil {
		return fmt.Sprintf("会话上下文超长（%d tokens，上限 %d）。网关已尝试裁剪，但仍超限；"+
			"请在客户端新建会话，或减少工具数量", have, max)
	}
	return strings.TrimSpace(upstreamMsg)
}

// sanitizeToolPairs 确保 assistant.tool_calls 与后续 tool 消息严格配对。
//
// 规则：
//   - assistant 声明了 tool_calls，就必须紧跟其全部对应的 tool 消息；
//     缺任何一条 → 整个调用声明与已出现的部分结果一起丢掉
//   - 没有任何 assistant 声明过的 tool 消息 → 丢掉
//   - 非 tool 消息不参与配对，原样保留
//
// 返回新切片，不修改入参。
func sanitizeToolPairs(msgs []json.RawMessage) []json.RawMessage {
	if isAnthropicMessages(msgs) {
		return sanitizeAnthropicPairs(msgs)
	}
	type parsed struct {
		role    string
		callIDs []string // assistant 的 tool_calls id 列表
		toolID  string   // tool 消息对应的 id
		raw     json.RawMessage
	}
	items := make([]parsed, len(msgs))
	for i, raw := range msgs {
		var p parsed
		p.raw = raw
		var m struct {
			Role      string          `json:"role"`
			ToolCalls json.RawMessage `json:"tool_calls"`
			ToolID    string          `json:"tool_call_id"`
		}
		if json.Unmarshal(raw, &m) == nil {
			p.role = m.Role
			p.toolID = m.ToolID
			if len(m.ToolCalls) > 0 {
				var calls []struct {
					ID string `json:"id"`
				}
				if json.Unmarshal(m.ToolCalls, &calls) == nil {
					for _, c := range calls {
						p.callIDs = append(p.callIDs, c.ID)
					}
				}
			}
		}
		items[i] = p
	}

	// 先算出每个 tool_call id 出现了几次、被声明过几次
	declared := map[string]bool{}
	for _, it := range items {
		for _, id := range it.callIDs {
			declared[id] = true
		}
	}
	answered := map[string]bool{}
	for _, it := range items {
		if it.role == "tool" && it.toolID != "" {
			answered[it.toolID] = true
		}
	}

	out := make([]json.RawMessage, 0, len(items))
	for _, it := range items {
		switch it.role {
		case "tool":
			// 结果必须有对应的调用声明，否则是孤立的
			if it.toolID == "" || !declared[it.toolID] {
				continue
			}
			out = append(out, it.raw)
		default:
			if len(it.callIDs) == 0 {
				out = append(out, it.raw)
				continue
			}
			// 声明了调用：要求每个 id 都有结果，否则整条声明作废
			complete := true
			for _, id := range it.callIDs {
				if !answered[id] {
					complete = false
					break
				}
			}
			if complete {
				out = append(out, it.raw)
			}
			// 不完整就丢掉这条 assistant 消息；
			// 它的 tool 结果会在后面因 declared 为空而被一并丢弃
			if !complete {
				for _, id := range it.callIDs {
					declared[id] = false
				}
			}
		}
	}

	// 第二轮：上面丢弃声明后，某些 tool 结果失去了归属，再筛一次
	final := make([]json.RawMessage, 0, len(out))
	live := map[string]bool{}
	for _, raw := range out {
		var m struct {
			ToolCalls json.RawMessage `json:"tool_calls"`
		}
		if json.Unmarshal(raw, &m) == nil && len(m.ToolCalls) > 0 {
			var calls []struct {
				ID string `json:"id"`
			}
			if json.Unmarshal(m.ToolCalls, &calls) == nil {
				for _, c := range calls {
					live[c.ID] = true
				}
			}
		}
	}
	for _, raw := range out {
		var m struct {
			Role   string `json:"role"`
			ToolID string `json:"tool_call_id"`
		}
		if json.Unmarshal(raw, &m) == nil && m.Role == "tool" {
			if m.ToolID == "" || !live[m.ToolID] {
				continue
			}
		}
		final = append(final, raw)
	}
	return final
}

// shrinkMessage 把单条超大消息截断到 limit 字节以内。
//
// 保留头尾各一半，中间替换成一行说明。为什么保留结尾：
// 用户最新问题、报错堆栈的最后一行往往在末尾，全砍掉会让模型答非所问。
//
// 支持 OpenAI 的两种 content 形态（字符串 / block 数组）与 tool 消息。
// 返回 ok=false 表示无法安全截断（结构不认识），调用方保持原样。
func shrinkMessage(raw json.RawMessage, limit int) (json.RawMessage, bool) {
	var m map[string]json.RawMessage
	if json.Unmarshal(raw, &m) != nil {
		return raw, false
	}
	craw, ok := m["content"]
	if !ok {
		return raw, false
	}

	var text string
	var isArray bool
	if json.Unmarshal(craw, &text) != nil {
		// 尝试 block 数组：只处理纯文本块，其它类型不冒险
		var parts []map[string]json.RawMessage
		if json.Unmarshal(craw, &parts) != nil {
			return raw, false
		}
		isArray = true
		var joined string
		for _, p := range parts {
			// 含 tool_use / tool_result / image 等非文本块时整体放弃截断：
			// 重写会把它们压成一段纯文本，等于把工具调用与图片丢掉 ——
			// 上游要么 400（配对断裂），要么模型答非所问。
			var typ string
			_ = json.Unmarshal(p["type"], &typ)
			if typ != "" && typ != "text" {
				return raw, false
			}
			var t string
			if json.Unmarshal(p["text"], &t) == nil {
				joined += t
			}
		}
		text = joined
	}

	if len(text) <= limit {
		return raw, false
	}

	half := limit / 2
	if half < 64 {
		half = 64
	}
	if half*2 >= len(text) {
		return raw, false
	}
	head, tail := text[:half], text[len(text)-half:]
	omitted := len(text) - half*2
	shrunk := head + fmt.Sprintf("\n\n[网关截断] 此处省略 %d 字符（单条消息过长）\n\n", omitted) + tail

	var buf []byte
	var err error
	if isArray {
		buf, err = json.Marshal([]map[string]any{{"type": "text", "text": shrunk}})
	} else {
		buf, err = json.Marshal(shrunk)
	}
	if err != nil {
		return raw, false
	}
	m["content"] = buf
	out, err := json.Marshal(m)
	if err != nil {
		return raw, false
	}
	return out, true
}

// trimmedEstimate 按当前消息数组估算 token。
func trimmedEstimate(msgs []json.RawMessage, toolsChars int) int {
	total := 0
	for _, raw := range msgs {
		total += estimateRawTokens(raw)
	}
	return total + toolsChars/toolsCharsPerToken
}

// DefaultPromptBudget 返回默认裁剪阈值，供网关做渐进式收紧的起点。
func DefaultPromptBudget() int { return maxPromptTokens }

// estimateTextTokens 估算一段文本的 token 数。
//
// 中日韩字符按 1 字符 1 token，其余按 4 字符 1 token。
// 这比「一律 char/2」准得多：
//   - 中文在 char/2 下被低估一半 → 裁剪该触发时不触发 → 上游 400
//   - 英文在 char/2 下被高估一倍 → 明明没超也裁掉 → 模型丢上下文
//
// 阈值 0x2E80 覆盖 CJK 部首、汉字、假名、韩文等区段。
func estimateTextTokens(s string) int {
	if s == "" {
		return 0
	}
	cjk, other := 0, 0
	for _, r := range s {
		if r >= 0x2E80 {
			cjk++
		} else {
			other++
		}
	}
	return cjk + (other+3)/4
}

// estimateRawTokens 估算一段原始 JSON 的 token 数（含引号与键名）。
func estimateRawTokens(raw []byte) int {
	return estimateTextTokens(string(raw))
}

// hasImageContent 判断一条消息的 content 里是否含图片块。
//
// OpenAI 形态是 [{"type":"image_url",...}]，Anthropic 是 [{"type":"image",...}]，
// 两种都认。
func hasImageContent(raw json.RawMessage) bool {
	if len(raw) == 0 {
		return false
	}
	// 字符串形态一定没有图片
	var s string
	if json.Unmarshal(raw, &s) == nil {
		return false
	}
	var blocks []struct {
		Type string `json:"type"`
	}
	if json.Unmarshal(raw, &blocks) != nil {
		return false
	}
	for _, b := range blocks {
		if b.Type == "image_url" || b.Type == "image" {
			return true
		}
	}
	return false
}

// isProtectedFromTruncate 判断一条消息是否禁止内容截断。
//
// system / developer 消息是行为指令，截了模型就变了；
// 含图片的消息截文本没意义（体积在 base64 里）。
func isProtectedFromTruncate(raw json.RawMessage) bool {
	var m struct {
		Role    string          `json:"role"`
		Content json.RawMessage `json:"content"`
	}
	if json.Unmarshal(raw, &m) != nil {
		return true
	}
	if m.Role == "system" || m.Role == "developer" {
		return true
	}
	return hasImageContent(m.Content)
}

// CapMaxTokens 把请求里的输出上限封顶。
//
// 只下调不上调：客户端要 100、上限 4096 时保持 100 不变；
// 客户端要 100000、上限 4096 时改为 4096。
// 目的是防止客户端传一个离谱的值导致上游拒单或费用失控。
//
// 同时处理 max_tokens 与 max_completion_tokens 两种字段名。
func CapMaxTokens(body []byte, cap int) []byte {
	if cap <= 0 || len(body) == 0 {
		return body
	}
	var m map[string]json.RawMessage
	if json.Unmarshal(body, &m) != nil {
		return body
	}
	changed := false
	for _, k := range []string{"max_tokens", "max_completion_tokens"} {
		raw, ok := m[k]
		if !ok {
			continue
		}
		var v float64
		if json.Unmarshal(raw, &v) != nil {
			continue
		}
		if v > float64(cap) {
			buf, err := json.Marshal(cap)
			if err != nil {
				continue
			}
			m[k] = buf
			changed = true
		}
	}
	if !changed {
		return body
	}
	out, err := json.Marshal(m)
	if err != nil {
		return body
	}
	return out
}

// isAnthropicMessages 判断 messages[] 是不是 Anthropic 形态。
//
// 判据：出现 role=user 且 content 里带 tool_result block，或
// role=assistant 且 content 里带 tool_use block。
// 只要见到一处就认定是 Anthropic 形态 —— OpenAI 形态不可能出现这两种 block。
func isAnthropicMessages(msgs []json.RawMessage) bool {
	for _, raw := range msgs {
		var m struct {
			Role    string          `json:"role"`
			Content json.RawMessage `json:"content"`
		}
		if json.Unmarshal(raw, &m) != nil {
			continue
		}
		if m.Role != "user" && m.Role != "assistant" {
			continue
		}
		var blocks []struct {
			Type string `json:"type"`
		}
		if json.Unmarshal(m.Content, &blocks) != nil {
			continue
		}
		for _, b := range blocks {
			if b.Type == "tool_use" || b.Type == "tool_result" {
				return true
			}
		}
	}
	return false
}

// sanitizeAnthropicPairs 保证 Anthropic 形态下 tool_use 与 tool_result 严格配对。
//
// 规则：
//   - assistant 里的 tool_use block 必须有对应的 tool_result（在后续 user 消息里）；
//     缺任何一个 → 该 tool_use block 从 content 里删掉
//   - user 里的 tool_result block 必须对应前面声明过的 tool_use；
//     找不到 → 该 tool_result block 删掉
//   - 一条消息的 content 被删空时，整条消息丢掉（Anthropic 不接受空 content）
//
// 与 OpenAI 形态的 sanitizeToolPairs 目标一致，只是 block 位置不同。
func sanitizeAnthropicPairs(msgs []json.RawMessage) []json.RawMessage {
	type block struct {
		Type      string          `json:"type"`
		ID        string          `json:"id"`
		ToolUseID string          `json:"tool_use_id"`
		Raw       json.RawMessage `json:"-"`
	}

	// 第一遍：收集所有被声明的 tool_use id 与所有出现的 tool_result id
	declared := map[string]bool{}
	answered := map[string]bool{}
	for _, raw := range msgs {
		var m struct {
			Content json.RawMessage `json:"content"`
		}
		if json.Unmarshal(raw, &m) != nil {
			continue
		}
		var blocks []struct {
			Type      string `json:"type"`
			ID        string `json:"id"`
			ToolUseID string `json:"tool_use_id"`
		}
		if json.Unmarshal(m.Content, &blocks) != nil {
			continue
		}
		for _, b := range blocks {
			switch b.Type {
			case "tool_use":
				if b.ID != "" {
					declared[b.ID] = true
				}
			case "tool_result":
				if b.ToolUseID != "" {
					answered[b.ToolUseID] = true
				}
			}
		}
	}
	// 只有「声明了且有结果」的才算真正可用
	live := map[string]bool{}
	for id := range declared {
		if answered[id] {
			live[id] = true
		}
	}

	out := make([]json.RawMessage, 0, len(msgs))
	for _, raw := range msgs {
		var m map[string]json.RawMessage
		if json.Unmarshal(raw, &m) != nil {
			out = append(out, raw)
			continue
		}
		craw, ok := m["content"]
		if !ok {
			out = append(out, raw)
			continue
		}
		var blocks []map[string]json.RawMessage
		if json.Unmarshal(craw, &blocks) != nil {
			// content 是字符串，不参与配对
			out = append(out, raw)
			continue
		}

		keptBlocks := make([]map[string]json.RawMessage, 0, len(blocks))
		for _, b := range blocks {
			var typ, id, toolUseID string
			_ = json.Unmarshal(b["type"], &typ)
			_ = json.Unmarshal(b["id"], &id)
			_ = json.Unmarshal(b["tool_use_id"], &toolUseID)
			switch typ {
			case "tool_use":
				if !live[id] {
					continue // 声明了但没结果 → 丢掉，否则上游报配对断裂
				}
			case "tool_result":
				if !live[toolUseID] {
					continue // 结果找不到对应声明 → 丢掉
				}
			}
			keptBlocks = append(keptBlocks, b)
		}
		if len(keptBlocks) == 0 {
			// content 被清空：整条丢掉（Anthropic 不接受空 content）
			continue
		}
		if len(keptBlocks) == len(blocks) {
			out = append(out, raw)
			continue
		}
		nb, err := json.Marshal(keptBlocks)
		if err != nil {
			out = append(out, raw)
			continue
		}
		m["content"] = nb
		merged, err := json.Marshal(m)
		if err != nil {
			out = append(out, raw)
			continue
		}
		out = append(out, merged)
	}
	return out
}

// fixAnthropicAlternation 修 Anthropic 的「角色必须交替」约束。
//
// 上游要求：第一条不是 assistant，相邻两条 role 不能相同。
// 裁剪按条丢弃必然破坏这两条，必须补回来，否则整份请求 400。
//
// 修法（最小改动，不改内容）：
//   - 开头若是 assistant：丢掉（没有对应用户提问的回复毫无意义）
//   - 相邻同 role：把后一条合并进前一条的 content 数组
func fixAnthropicAlternation(msgs []json.RawMessage) []json.RawMessage {
	type item struct {
		role   string
		blocks []map[string]json.RawMessage
		str    *string // content 是纯字符串时走这里
		raw    json.RawMessage
	}
	items := make([]item, 0, len(msgs))
	for _, raw := range msgs {
		var m struct {
			Role    string          `json:"role"`
			Content json.RawMessage `json:"content"`
		}
		if json.Unmarshal(raw, &m) != nil {
			continue
		}
		it := item{role: m.Role, raw: raw}
		var blocks []map[string]json.RawMessage
		if json.Unmarshal(m.Content, &blocks) == nil {
			it.blocks = blocks
		} else {
			var s string
			if json.Unmarshal(m.Content, &s) == nil {
				it.str = &s
			}
		}
		items = append(items, it)
	}

	// 丢掉开头的 assistant
	for len(items) > 0 && items[0].role == "assistant" {
		items = items[1:]
	}

	merged := make([]item, 0, len(items))
	for _, it := range items {
		if n := len(merged); n > 0 && merged[n-1].role == it.role {
			prev := &merged[n-1]
			// 统一成 block 数组再拼
			if prev.blocks == nil {
				if prev.str != nil && *prev.str != "" {
					prev.blocks = []map[string]json.RawMessage{
						{"type": json.RawMessage(`"text"`), "text": mustJSON(*prev.str)},
					}
				} else {
					prev.blocks = []map[string]json.RawMessage{}
				}
				prev.str = nil
			}
			if it.blocks != nil {
				prev.blocks = append(prev.blocks, it.blocks...)
			} else if it.str != nil && *it.str != "" {
				prev.blocks = append(prev.blocks, map[string]json.RawMessage{
					"type": json.RawMessage(`"text"`), "text": mustJSON(*it.str),
				})
			}
			prev.raw = nil // 标记需要重新序列化
			continue
		}
		merged = append(merged, it)
	}

	out := make([]json.RawMessage, 0, len(merged))
	for _, it := range merged {
		if it.raw != nil {
			out = append(out, it.raw)
			continue
		}
		m := map[string]json.RawMessage{"role": mustJSON(it.role)}
		if it.blocks != nil {
			nb, err := json.Marshal(it.blocks)
			if err != nil {
				continue
			}
			m["content"] = nb
		} else if it.str != nil {
			m["content"] = mustJSON(*it.str)
		} else {
			m["content"] = json.RawMessage(`""`)
		}
		nb, err := json.Marshal(m)
		if err != nil {
			continue
		}
		out = append(out, nb)
	}
	return out
}

// mustJSON 把任意值序列化成 json.RawMessage；失败时返回空字符串字面量。
func mustJSON(v any) json.RawMessage {
	b, err := json.Marshal(v)
	if err != nil {
		return json.RawMessage(`""`)
	}
	return b
}

// DefaultBodyByteCeiling 是请求体的字节级安全线（4 MiB）。
//
// 为什么 token 预算之外还要一道字节闸：
// token 估算是「按字符密度推」的近似值，遇到 JSON 转义、base64 图片、
// 大量短键名时明显偏低。实测证据（Trae 上游，2026-12-03）：
//   - 4,181,226 字节的请求全部 200
//   - 6,293,279 字节的请求 7 次全部被 4026（HTTP 429）中途掐断
//
// 而 6.29MB 按 estimateTextTokens 只估出约 157 万 token ——
// 若用户把 trimBudget 配到 200 万，token 闸根本不会触发，请求照样发出去送死。
// 所以补一道只看字节的硬闸，与预算配置无关。
const DefaultBodyByteCeiling = 4 << 20

// minBodyTrimBudget 是字节闸重裁时的预算下限。
// 比 gateway 的 minTrimBudget 更保守：字节闸已经确定超线，
// 宁可多丢历史也要把请求塞进上游能吃下的体积。
const minBodyTrimBudget = 120_000

// TrimToBodyBytes 在 token 预算裁剪之外，再按字节上限兜底收紧。
//
// 流程：
//  1. 先按 token 预算裁一次（原有逻辑）
//  2. 结果仍超过 maxBytes 时，按「实际字节 / 上限」的比例压预算重裁，
//     最多 8 轮，直到进线或预算触底
//
// maxBytes<=0 表示不设字节闸，直接返回 token 裁剪结果。
//
// 返回的 TrimResult.Estimated 是最后一次估算值；Trimmed 表示是否动过请求体。
func TrimToBodyBytes(body []byte, budget int, maxBytes int) (*TrimResult, error) {
	res, err := TrimContextTo(body, budget)
	if err != nil || res == nil {
		return res, err
	}
	if maxBytes <= 0 || len(res.Body) <= maxBytes {
		return res, nil
	}

	// 字节超线：按比例压预算重裁。
	// 每次都从「原始 body」出发，不在已裁产物上二次裁 ——
	// 二次裁会把锚点与近期窗口越切越碎，模型直接看不到任务目标。
	cur := res
	curBudget := budget
	if curBudget <= 0 {
		curBudget = DefaultPromptBudget()
	}
	for round := 0; round < 8 && len(cur.Body) > maxBytes; round++ {
		ratio := float64(maxBytes) / float64(len(cur.Body))
		// 留 10% 余量给「压缩比与预算不成正比」的非线性
		next := int(float64(curBudget) * ratio * 9 / 10)
		if next < minBodyTrimBudget {
			next = minBodyTrimBudget
		}
		if next >= curBudget && curBudget > minBodyTrimBudget {
			break
		}
		curBudget = next
		nr, nerr := TrimContextTo(body, curBudget)
		if nerr != nil || nr == nil {
			break
		}
		// 没进一步变小就别再转了
		if len(nr.Body) >= len(cur.Body) {
			cur = nr
			break
		}
		cur = nr
	}
	// 标记：即便 token 估算说没裁，只要字节闸动过手就要算「已裁剪」
	if len(cur.Body) < len(body) {
		cur.Trimmed = true
		if cur.Before == 0 {
			cur.Before = estimateRawTokens(body)
		}
	}
	return cur, nil
}
