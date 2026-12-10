package gateway

import (
	"hash/fnv"
	"strings"
	"unicode"
	"unicode/utf8"
)

// 流式复读熔断（对齐上游 StreamLoopGuard / magpie loop_guard.go）。
//
// 识别模型在思考/正文里陷入「短句反复打转」或「无断句长复读」，
// 在熔断时通知转发层切断上游 SSE，避免白烧额度、长时持锁发热。
//
// 保守设计（防误杀代码/表格/十六进制）：
//   - 只有「含字母词」的单元才纳入循环判定，纯数字/符号/代码行不算；
//   - 单一字符填充（如 ===== 或 ······）不算；
//   - 短句循环要窗口内不同单元很少（≤24）且样本足够（≥256）；
//   - run-on 要连续 2 个 4096 字符无断句单元都落在同一小词表（≤8）内。
//
// 常量照抄上游。
const (
	loopWindow    = 256
	loopDistinct  = 24
	unitMost      = 4096
	runOnUnits    = 2
	runOnDistinct = 8
)

// loopTrip 是一次熔断判定。Reason 只含事实，不含任何请求内容（无隐私泄露）。
type loopTrip struct {
	Channel string // "thinking" / "content"
	Reason  string // "run-on" / "repeat"
	Detail  string
}

// LoopGuard 检测单个输出通道的复读。思考与正文各用一个实例。
type LoopGuard struct {
	think *unitRun
	text  *unitRun
}

func NewLoopGuard() *LoopGuard {
	return &LoopGuard{think: &unitRun{}, text: &unitRun{}}
}

// Feed 喂入一帧的 thinking 与 content delta。任一通道命中就返回 trip。
func (g *LoopGuard) Feed(thinking, content string) *loopTrip {
	if thinking != "" {
		if t := g.think.add(thinking); t != nil {
			t.Channel = "thinking"
			return t
		}
	}
	if content != "" {
		if t := g.text.add(content); t != nil {
			t.Channel = "content"
			return t
		}
	}
	return nil
}

type unitRun struct {
	cur      strings.Builder
	stop     bool
	lettered bool
	ring     [loopWindow]uint64
	n        int
	counts   map[uint64]*unitCount
	order    []uint64 // 用于稳定淘汰时保持顺序（非必需，仅辅助）
	runOn    int
}

type unitCount struct {
	text string // 预览
	n    int
	at   int
}

// add 逐 rune 处理一段 delta。遇到句末/换行即结算一个单元。
func (u *unitRun) add(s string) *loopTrip {
	for _, cp := range s {
		if cp == '\n' {
			if t := u.end(); t != nil {
				return t
			}
			continue
		}
		if u.stop && unicode.IsSpace(cp) {
			if t := u.end(); t != nil {
				return t
			}
			continue
		}
		u.cur.WriteRune(cp)
		switch cp {
		case '.', '!', '?':
			u.stop = u.lettered
		case '。', '！', '？':
			if t := u.end(); t != nil {
				return t
			}
			continue
		default:
			u.stop = false
			u.lettered = u.lettered || unicode.IsLetter(cp)
		}
		if u.cur.Len() >= unitMost {
			words := runOnWords(u.cur.String())
			if words != nil {
				u.runOn++
				if u.runOn >= runOnUnits {
					return &loopTrip{Reason: "run-on", Detail: strings.Join(words, ",")}
				}
			} else {
				u.runOn = 0
			}
			if t := u.end(); t != nil {
				return t
			}
		}
	}
	return nil
}

func (u *unitRun) end() *loopTrip {
	raw := u.cur.String()
	if utf8.RuneCountInString(raw) < unitMost {
		if utf8.RuneCountInString(raw) < unitMost/8 || runOnWords(raw) == nil {
			u.runOn = 0
		}
	}
	u.cur.Reset()
	u.stop = false
	u.lettered = false

	key := unitKey(raw)
	if key == "" {
		return nil
	}
	sum := fnv64(key)
	if u.counts == nil {
		u.counts = map[uint64]*unitCount{}
	}
	slot := u.n % loopWindow
	if u.n >= loopWindow {
		old := u.ring[slot]
		if prev := u.counts[old]; prev != nil {
			prev.n--
			if prev.n == 0 {
				delete(u.counts, old)
			}
		}
	}
	u.ring[slot] = sum
	uc := u.counts[sum]
	if uc == nil {
		preview := strings.TrimSpace(raw)
		if utf8.RuneCountInString(preview) > 40 {
			rs := []rune(preview)
			preview = string(rs[:40]) + "…"
		}
		uc = &unitCount{text: preview, at: u.n}
		u.counts[sum] = uc
		u.order = append(u.order, sum)
	}
	uc.n++
	u.n++
	if len(u.counts) > loopDistinct {
		// 上游这里会做周期检测（cycle.period），Go 版保守起见不判周期，
		// 只在「不同单元过多」时直接放行 —— 宁可漏判，不误杀正常多样输出。
		return nil
	}
	if u.n < loopWindow {
		return nil
	}
	// 窗口内不同单元少，还要「最高频单元占比过半」才判循环。
	// 只靠 distinct≤24 会误杀「少数几种代码行反复出现」这类正常输出
	// （实测 6 行代码循环 63 轮被误杀）——真复读一定是一种单元压倒性占比，
	// 而代码/表格的几种行是均匀分布的。占比门槛是防误杀的关键。
	var top *unitCount
	for _, c := range u.counts {
		if top == nil || c.n > top.n || (c.n == top.n && c.at < top.at) {
			top = c
		}
	}
	if top == nil || top.n*2 <= u.n {
		return nil
	}
	return &loopTrip{Reason: "repeat", Detail: top.text}
}

// unitKey 归一化一个单元：去首尾空白与标点，必须有字母词，转小写。
func unitKey(raw string) string {
	s := strings.TrimSpace(raw)
	s = strings.TrimRightFunc(s, func(r rune) bool {
		return unicode.IsSpace(r) || strings.ContainsRune(".!?。！？,，;；:：…", r)
	})
	if !hasWord(s) {
		return ""
	}
	return strings.ToLower(s)
}

// hasWord 判断是否有「连续的、只含字母（不含数字）的词」。
// 纯数字、纯符号、单字符填充都不算 —— 这是防误杀代码/表格的关键。
func hasWord(s string) bool {
	if s == "" || isSingleCharFill(s) {
		return false
	}
	letters := false
	digits := false
	for _, cp := range s {
		if (unicode.IsLetter(cp) || unicode.IsDigit(cp)) || cp == '_' {
			letters = letters || unicode.IsLetter(cp)
			digits = digits || unicode.IsDigit(cp)
			continue
		}
		if letters && !digits {
			return true
		}
		letters, digits = false, false
	}
	return letters && !digits
}

func isSingleCharFill(s string) bool {
	if utf8.RuneCountInString(s) < 16 {
		return false
	}
	first := rune(-1)
	nonSpace := 0
	for _, cp := range s {
		if unicode.IsSpace(cp) {
			continue
		}
		nonSpace++
		if first < 0 {
			first = cp
		} else if cp != first {
			return false
		}
	}
	return nonSpace >= 16
}

// runOnWords 检测「无断句长复读」：同字符周期串，或极小词表高频重复。
// 非 nil 表示命中，返回用于诊断的重复单元（不含完整请求内容）。
func runOnWords(s string) []string {
	if !hasWord(s) {
		return nil
	}
	rs := []rune(s)
	// 同字符周期：周期 p，整串满足 s[i]==s[i-p]
	for p := 1; 4*p <= len(rs); p++ {
		if rs[p] != rs[0] {
			continue
		}
		ok := true
		for i := p; i < len(rs); i++ {
			if rs[i] != rs[i-p] {
				ok = false
				break
			}
		}
		if ok {
			end := p
			if end > 40 {
				end = 40
			}
			return []string{string(rs[:end])}
		}
	}
	// 极小词表高频重复：空格/标点分词，不同词 ≤8，且词密度足够。
	counts := map[string]int{}
	lower := strings.ToLower(s)
	var token strings.Builder
	words := 0
	flush := func() {
		if token.Len() == 0 {
			return
		}
		w := token.String()
		token.Reset()
		words++
		counts[w]++
		if len(counts) > runOnDistinct {
			return
		}
	}
	for _, cp := range lower {
		if (unicode.IsLetter(cp) || unicode.IsDigit(cp)) || cp == '_' {
			token.WriteRune(cp)
		} else {
			flush()
		}
	}
	flush()
	if len(counts) > runOnDistinct {
		return nil
	}
	// 词密度：词数*32 >= 字符数（与上游一致）
	if words*32 < utf8.RuneCountInString(s) {
		return nil
	}
	// 返回结果里只放出现最多的几个词，避免把整段内容带出去。
	type kv struct {
		w string
		n int
	}
	list := make([]kv, 0, len(counts))
	for w, n := range counts {
		list = append(list, kv{w, n})
	}
	// 简单选择排序取前 3（词表≤8，够用）
	for i := 0; i < len(list) && i < 3; i++ {
		best := i
		for j := i + 1; j < len(list); j++ {
			if list[j].n > list[best].n {
				best = j
			}
		}
		list[i], list[best] = list[best], list[i]
	}
	out := []string{}
	for i := 0; i < len(list) && i < 3; i++ {
		out = append(out, list[i].w)
	}
	return out
}

func fnv64(s string) uint64 {
	h := fnv.New64a()
	_, _ = h.Write([]byte(s))
	return h.Sum64()
}
