package gateway

// 按 DeepSeek 官方价目估算每次调用的费用（对齐 38 WorkBuddy Manager 的
// server/services/pricing.py）。
//
// 三条规则与 Manager 一致：
//  1. 价目是「一串带 effective_from 的版本」，每笔费用按它自己的时间戳去找当时
//     生效的那一版，改价不影响历史账。
//  2. 高峰/空闲两档差一倍：北京时间周一至周五（不含法定节假日）9:00-12:00、
//     14:00-18:00 为高峰，其余为空闲。判定必须用北京时间，不能跟随设备时区。
//  3. 没收录价目的模型返回「未计价」，绝不返回 0。
//
// 缓存口径：上游的输入 token 含缓存，命中部分按命中价、其余按未命中价；
// 上游没报缓存时整段按未命中价（高估方向，保守）。

import (
	"encoding/json"
	"math"
	"sort"
	"strconv"
	"strings"
	"sync"
	"time"
)

// pricingTable 是内置价目表的结构，字段名与 Manager 的 pricing.json 一致，
// 面板里粘贴自定义价目时也沿用同一格式。
type pricingTable struct {
	Currency     string            `json:"currency"`
	Versions     []pricingVersion  `json:"versions"`
	ModelAliases map[string]string `json:"model_aliases"`
}

type pricingVersion struct {
	EffectiveFrom string                  `json:"effective_from"`
	VerifiedAt    string                  `json:"verified_at"`
	Source        string                  `json:"source"`
	SourceNote    string                  `json:"source_note"`
	PeakDays      []int                   `json:"peak_days"`
	PeakWindows   [][2]int                `json:"peak_windows"`
	Holidays      map[string][]string     `json:"holidays"`
	Models        map[string]pricingEntry `json:"models"`
}

type pricingEntry struct {
	Label     string      `json:"label"`
	CacheHit  priceByBand `json:"cache_hit,omitempty"`
	CacheMiss priceByBand `json:"cache_miss,omitempty"`
	Output    priceByBand `json:"output,omitempty"`
}

type priceByBand struct {
	Peak    *float64 `json:"peak,omitempty"`
	OffPeak *float64 `json:"off_peak,omitempty"`
}

func fptr(v float64) *float64 { return &v }

// builtinPricing 是打包进模块的官方价目（2026-09-01 版，2026-11-02 核对）。
// 官方调价时在面板「自定义价目」里追加新版本即可，不必重新发版。
var builtinPricing = pricingTable{
	Currency: "CNY",
	Versions: []pricingVersion{{
		EffectiveFrom: "2026-09-01",
		VerifiedAt:    "2026-11-02",
		Source:        "https://api-docs.deepseek.com/zh-cn/quick_start/pricing",
		SourceNote:    "空闲时段价格为高峰时段的一半；北京时间周一至周五（不含中国法定节假日）9:00-12:00、14:00-18:00 为高峰时段。",
		PeakDays:      []int{1, 2, 3, 4, 5},
		PeakWindows:   [][2]int{{9, 12}, {14, 18}},
		Holidays: map[string][]string{"2026": {
			"2026-01-01", "2026-01-02", "2026-01-03",
			"2026-02-15", "2026-02-16", "2026-02-17", "2026-02-18", "2026-02-19",
			"2026-02-20", "2026-02-21", "2026-02-22", "2026-02-23",
			"2026-04-04", "2026-04-05", "2026-04-06",
			"2026-05-01", "2026-05-02", "2026-05-03", "2026-05-04", "2026-05-05",
			"2026-06-19", "2026-06-20", "2026-06-21",
			"2026-09-25", "2026-09-26", "2026-09-27",
			"2026-10-01", "2026-10-02", "2026-10-03", "2026-10-04", "2026-10-05",
			"2026-10-06", "2026-10-07",
		}},
		Models: map[string]pricingEntry{
			"deepseek-flash": {
				Label:     "DeepSeek-V4.1-Flash",
				CacheHit:  priceByBand{Peak: fptr(0.04), OffPeak: fptr(0.02)},
				CacheMiss: priceByBand{Peak: fptr(2.0), OffPeak: fptr(1.0)},
				Output:    priceByBand{Peak: fptr(8.0), OffPeak: fptr(4.0)},
			},
			"deepseek-v4-pro": {
				Label:     "DeepSeek-V4-Pro",
				CacheHit:  priceByBand{Peak: fptr(0.3), OffPeak: fptr(0.15)},
				CacheMiss: priceByBand{Peak: fptr(9.0), OffPeak: fptr(4.5)},
				Output:    priceByBand{Peak: fptr(27.0), OffPeak: fptr(13.5)},
			},
		},
	}},
	ModelAliases: map[string]string{
		"deepseek-flash":               "deepseek-flash",
		"deepseek-v4.1-flash":          "deepseek-flash",
		"deepseek-v4-flash":            "deepseek-flash",
		"deepseek-v4-flash-vision-exp": "deepseek-flash",
		"deepseek-v4-pro":              "deepseek-v4-pro",
	},
}

// cst 是价目判定用的北京时间（UTC+8，无夏令时），不依赖设备时区。
var cst = time.FixedZone("CST", 8*3600)

var (
	pricingMu       sync.RWMutex
	pricingOverride string // 面板保存的自定义价目（JSON），空表示用内置
)

func setPricingOverride(raw string) { pricingMu.Lock(); pricingOverride = raw; pricingMu.Unlock() }

func pricingOverrideRaw() string {
	pricingMu.RLock()
	defer pricingMu.RUnlock()
	return pricingOverride
}

// mergedPricing 内置表 + 覆盖表，按 effective_from 升序；覆盖版同一天排在后面，
// 因此同日以覆盖为准。合并是按规则字段逐项覆盖（不是按整版本二选一）：
// 覆盖写了的字段（价目、别名、峰谷时段、节假日）用覆盖的，没写的继承内置，
// 所以可以只贴一个模型的新价，不必复制整张表。
func mergedPricing() pricingTable {
	// 内置表必须深拷贝后再合并。之前这里只复制了结构体，Models 等 map
	// 仍与 builtinPricing 共享；面板写入同日覆盖或别名时会直接改到内置表，
	// 清空覆盖后旧值还在，并发查价还可能触发 Go 的 map 并发读写 fatal。
	base := clonePricingTable(builtinPricing)
	if raw := strings.TrimSpace(pricingOverrideRaw()); raw != "" {
		var over pricingTable
		if err := json.Unmarshal([]byte(raw), &over); err == nil {
			// 先把覆盖里的模型键按别名归一，再和内置表合并。
			// 否则同日覆盖写了 deepseek-v4.1-flash，会与内置的
			// deepseek-flash 并存；规范化时规范键又压过别名，覆盖看似保存了却不生效。
			aliases := map[string]string{}
			for k, v := range base.ModelAliases {
				aliases[k] = v
			}
			for k, v := range over.ModelAliases {
				aliases[k] = v
			}
			for i := range over.Versions {
				normalizeVersionAliasKeys(&over.Versions[i], aliases)
			}
			// 先按 effective_from 对齐：同日期的覆盖版替换内置版，不同日期的追加。
			byDay := map[string]*pricingVersion{}
			order := []string{}
			for i := range base.Versions {
				v := base.Versions[i]
				if _, ok := byDay[v.EffectiveFrom]; !ok {
					order = append(order, v.EffectiveFrom)
				}
				byDay[v.EffectiveFrom] = &v
			}
			for i := range over.Versions {
				ov := over.Versions[i]
				if bv, ok := byDay[ov.EffectiveFrom]; ok {
					mergeVersion(bv, &ov)
					continue
				}
				cp := ov
				cp.Models = clonePricingModels(ov.Models)
				byDay[ov.EffectiveFrom] = &cp
				order = append(order, ov.EffectiveFrom)
			}
			sort.Strings(order)
			versions := make([]pricingVersion, 0, len(order))
			for _, d := range order {
				versions = append(versions, *byDay[d])
			}
			base.Versions = versions
			if over.Currency != "" {
				base.Currency = over.Currency
			}
			if len(over.ModelAliases) > 0 {
				for k, v := range over.ModelAliases {
					if base.ModelAliases == nil {
						base.ModelAliases = map[string]string{}
					}
					base.ModelAliases[k] = v
				}
			}
		}
	}
	// 新版本只写部分字段时，峰谷规则、节假日和未改价模型都要从上一版继承。
	inheritPricingVersions(&base)
	// 面板可能用别名（deepseek-v4.1-flash）作为模型键；查价会先归一到
	// 规范键，所以保存时也要把键归一，否则价格表看得见、实际不生效。
	normalizePricingAliasKeys(&base)
	return base
}

// clonePricingTable 深拷贝价目表，确保后续合并不会写回 builtinPricing。
func clonePricingTable(in pricingTable) pricingTable {
	out := pricingTable{Currency: in.Currency, ModelAliases: map[string]string{}}
	for k, v := range in.ModelAliases {
		out.ModelAliases[k] = v
	}
	out.Versions = make([]pricingVersion, len(in.Versions))
	for i, v := range in.Versions {
		nv := v
		nv.PeakDays = append([]int(nil), v.PeakDays...)
		nv.PeakWindows = append([][2]int(nil), v.PeakWindows...)
		nv.Holidays = map[string][]string{}
		for y, days := range v.Holidays {
			nv.Holidays[y] = append([]string(nil), days...)
		}
		nv.Models = clonePricingModels(v.Models)
		out.Versions[i] = nv
	}
	return out
}

func clonePricingModels(in map[string]pricingEntry) map[string]pricingEntry {
	out := make(map[string]pricingEntry, len(in))
	for k, v := range in {
		out[k] = pricingEntry{
			Label:     v.Label,
			CacheHit:  clonePriceBand(v.CacheHit),
			CacheMiss: clonePriceBand(v.CacheMiss),
			Output:    clonePriceBand(v.Output),
		}
	}
	return out
}

func clonePriceBand(in priceByBand) priceByBand {
	out := priceByBand{}
	if in.Peak != nil {
		v := *in.Peak
		out.Peak = &v
	}
	if in.OffPeak != nil {
		v := *in.OffPeak
		out.OffPeak = &v
	}
	return out
}

// inheritPricingVersions 让每个版本继承上一版未声明的规则与模型价格。
// 只改价格时不必复制整张表；只给某个模型调价也不会让其它模型变未计价。
func inheritPricingVersions(t *pricingTable) {
	var prev *pricingVersion
	for i := range t.Versions {
		v := &t.Versions[i]
		if prev != nil {
			if len(v.PeakDays) == 0 {
				v.PeakDays = append([]int(nil), prev.PeakDays...)
			}
			if len(v.PeakWindows) == 0 {
				v.PeakWindows = append([][2]int(nil), prev.PeakWindows...)
			}
			if len(v.Holidays) == 0 {
				v.Holidays = map[string][]string{}
				for y, days := range prev.Holidays {
					v.Holidays[y] = append([]string(nil), days...)
				}
			}
		}
		models := map[string]pricingEntry{}
		if prev != nil {
			models = clonePricingModels(prev.Models)
		}
		for name, e := range v.Models {
			models[name] = mergePricingEntry(models[name], e)
		}
		v.Models = models
		prev = v
	}
}

// mergePricingEntry 把 over 叠到 base 上，只覆盖真正写了的字段。
func mergePricingEntry(base, over pricingEntry) pricingEntry {
	if over.Label != "" {
		base.Label = over.Label
	}
	base.CacheHit = mergeBand(base.CacheHit, over.CacheHit)
	base.CacheMiss = mergeBand(base.CacheMiss, over.CacheMiss)
	base.Output = mergeBand(base.Output, over.Output)
	return base
}

// normalizeVersionAliasKeys 用一个现成的别名表折叠某版本的模型键。
func normalizeVersionAliasKeys(v *pricingVersion, aliases map[string]string) {
	if v == nil || len(v.Models) == 0 {
		return
	}
	keys := make([]string, 0, len(v.Models))
	for name := range v.Models {
		keys = append(keys, name)
	}
	for _, name := range keys {
		canonical := aliases[name]
		if canonical == "" || canonical == name {
			continue
		}
		e := v.Models[name]
		if existing, ok := v.Models[canonical]; ok {
			v.Models[canonical] = mergePricingEntry(e, existing)
		} else {
			v.Models[canonical] = e
		}
		delete(v.Models, name)
	}
}

// normalizePricingAliasKeys 把 models 里的别名键折叠到规范键。
func normalizePricingAliasKeys(t *pricingTable) {
	if len(t.ModelAliases) == 0 {
		return
	}
	for i := range t.Versions {
		v := &t.Versions[i]
		keys := make([]string, 0, len(v.Models))
		for name := range v.Models {
			keys = append(keys, name)
		}
		for _, name := range keys {
			canonical := t.ModelAliases[name]
			if canonical == "" || canonical == name {
				continue
			}
			e := v.Models[name]
			if existing, ok := v.Models[canonical]; ok {
				// 规范键已经写好时以规范键为准，别名只补缺字段。
				v.Models[canonical] = mergePricingEntry(e, existing)
			} else {
				v.Models[canonical] = e
			}
			delete(v.Models, name)
		}
	}
}

// mergeVersion 把面板覆盖的版本叠到同日期的基础版本上。
// 价目按模型逐项合并，给出部分价格字段时用「覆盖版 → 同日期内置版 → 上一版」
// 的顺序找缺失字段，只覆盖真正写了的字段。
func mergeVersion(base, over *pricingVersion) {
	if over.VerifiedAt != "" {
		base.VerifiedAt = over.VerifiedAt
	}
	if over.Source != "" {
		base.Source = over.Source
	}
	if over.SourceNote != "" {
		base.SourceNote = over.SourceNote
	}
	if len(over.PeakDays) > 0 {
		base.PeakDays = over.PeakDays
	}
	if len(over.PeakWindows) > 0 {
		base.PeakWindows = over.PeakWindows
	}
	if len(over.Holidays) > 0 {
		base.Holidays = over.Holidays
	}
	if base.Models == nil {
		base.Models = map[string]pricingEntry{}
	}
	for name, oe := range over.Models {
		be := base.Models[name]
		if oe.Label != "" {
			be.Label = oe.Label
		}
		be.CacheHit = mergeBand(be.CacheHit, oe.CacheHit)
		be.CacheMiss = mergeBand(be.CacheMiss, oe.CacheMiss)
		be.Output = mergeBand(be.Output, oe.Output)
		base.Models[name] = be
	}
}

func mergeBand(base, over priceByBand) priceByBand {
	if over.Peak != nil {
		base.Peak = over.Peak
	}
	if over.OffPeak != nil {
		base.OffPeak = over.OffPeak
	}
	return base
}

func sortPricingVersions(v []pricingVersion) {
	for i := 1; i < len(v); i++ {
		for j := i; j > 0 && v[j].EffectiveFrom < v[j-1].EffectiveFrom; j-- {
			v[j], v[j-1] = v[j-1], v[j]
		}
	}
}

// pricingCurrent 返回内置表，并把面板覆盖叠上去。
func pricingCurrent() pricingTable { return mergedPricing() }

func pricingVersionFor(t time.Time) *pricingVersion {
	table := mergedPricing()
	day := t.In(cst).Format("2006-01-02")
	var chosen *pricingVersion
	for i := range table.Versions {
		if table.Versions[i].EffectiveFrom <= day {
			v := table.Versions[i]
			chosen = &v
		}
	}
	return chosen
}

// normalizePricingModel 把上游模型名折成价目表里的键；前缀 workbuddy/cn:/global:
// 都要剥掉，没收录的返回 ""。
func normalizePricingModel(model string) string {
	name := strings.ToLower(strings.TrimSpace(model))
	if i := strings.LastIndex(name, "/"); i >= 0 {
		name = name[i+1:]
	}
	for _, prefix := range []string{"cn:", "global:"} {
		name = strings.TrimPrefix(name, prefix)
	}
	if name == "" {
		return ""
	}
	table := mergedPricing()
	if alias, ok := table.ModelAliases[name]; ok {
		name = alias
	}
	for _, v := range table.Versions {
		if _, ok := v.Models[name]; ok {
			return name
		}
	}
	return ""
}

func pricingIsPeak(t time.Time, v *pricingVersion) bool {
	if v == nil {
		return false
	}
	lt := t.In(cst)
	days := v.PeakDays
	if len(days) == 0 {
		days = []int{1, 2, 3, 4, 5}
	}
	ok := false
	for _, d := range days {
		if int(lt.Weekday()) == d || (d == 7 && lt.Weekday() == 0) {
			ok = true
			break
		}
	}
	if !ok {
		return false
	}
	for _, h := range v.Holidays[lt.Format("2006")] {
		if h == lt.Format("2006-01-02") {
			return false
		}
	}
	windows := v.PeakWindows
	if len(windows) == 0 {
		windows = [][2]int{{9, 12}, {14, 18}}
	}
	for _, w := range windows {
		if w[0] <= lt.Hour() && lt.Hour() < w[1] {
			return true
		}
	}
	return false
}

func pickPrice(b priceByBand, peak bool) (float64, bool) {
	var v *float64
	if peak {
		v = b.Peak
		if v == nil {
			v = b.OffPeak
		}
	} else {
		v = b.OffPeak
		if v == nil {
			v = b.Peak
		}
	}
	if v == nil {
		return 0, false
	}
	return *v, true
}

// estimateCostYuan 估算一次调用的费用（元）。模型未收录时返回 (0,false)。
// cacheRead 是命中缓存的输入 token 数；cacheKnown=false 表示上游没报缓存，
// 此时整段输入按未命中价。
func estimateCostYuan(model string, in, out int, cacheRead int64, cacheKnown bool, ts time.Time) (float64, bool) {
	key := normalizePricingModel(model)
	if key == "" {
		return 0, false
	}
	v := pricingVersionFor(ts)
	if v == nil {
		return 0, false
	}
	entry, ok := v.Models[key]
	if !ok {
		return 0, false
	}
	peak := pricingIsPeak(ts, v)
	hitPrice, hasHit := pickPrice(entry.CacheHit, peak)
	missPrice, hasMiss := pickPrice(entry.CacheMiss, peak)
	outPrice, hasOut := pickPrice(entry.Output, peak)
	if !hasMiss || !hasOut {
		return 0, false
	}
	if !hasHit {
		hitPrice = missPrice
	}
	pt := int64(in)
	if pt < 0 {
		pt = 0
	}
	ct := int64(out)
	if ct < 0 {
		ct = 0
	}
	var hit, miss int64
	if cacheKnown && cacheRead > 0 {
		hit = cacheRead
		if hit > pt {
			hit = pt
		}
		miss = pt - hit
	} else {
		miss = pt
	}
	total := (float64(hit)*hitPrice + float64(miss)*missPrice + float64(ct)*outPrice) / 1e6
	return math.Round(total*1e6) / 1e6, true
}

// pricingDescribe 给面板「计费价格」用的数据。
func pricingDescribe(ts time.Time) map[string]any {
	table := mergedPricing()
	active := pricingVersionFor(ts)
	var versions []map[string]any
	for _, v := range table.Versions {
		item := map[string]any{
			"effective_from": v.EffectiveFrom,
			"verified_at":    v.VerifiedAt,
			"source":         v.Source,
			"source_note":    v.SourceNote,
			"peak_days":      v.PeakDays,
			"peak_windows":   v.PeakWindows,
			"models":         v.Models,
		}
		if v.VerifiedAt != "" {
			if d, err := time.ParseInLocation("2006-01-02", v.VerifiedAt, cst); err == nil {
				item["age_days"] = int(ts.In(cst).Sub(d).Hours() / 24)
			}
		}
		versions = append(versions, item)
	}
	var priced []string
	seen := map[string]bool{}
	for _, v := range table.Versions {
		for name := range v.Models {
			if !seen[name] {
				seen[name] = true
				priced = append(priced, name)
			}
		}
	}
	sortStrings(priced)
	// 当前年与下一年都要有节假日安排；12 月时缺下一年会按高峰价误算。
	var missing []string
	if active != nil {
		year := ts.In(cst).Year()
		for _, y := range []int{year, year + 1} {
			key := strconv.Itoa(y)
			if len(active.Holidays[key]) == 0 {
				missing = append(missing, key)
			}
		}
	}
	over := strings.TrimSpace(pricingOverrideRaw()) != ""
	peak := pricingIsPeak(ts, active)
	var rows []map[string]any
	if active != nil {
		for name, e := range active.Models {
			push := func(b priceByBand) map[string]any {
				v := map[string]any{}
				if x, ok := pickPrice(b, true); ok {
					v["peak"] = x
				}
				if x, ok := pickPrice(b, false); ok {
					v["idle"] = x
				}
				return v
			}
			hit, miss, out := push(e.CacheHit), push(e.CacheMiss), push(e.Output)
			rows = append(rows, map[string]any{
				"model":          name,
				"cache_hit_peak": hit["peak"], "cache_hit_idle": hit["idle"],
				"cache_miss_peak": miss["peak"], "cache_miss_idle": miss["idle"],
				"output_peak": out["peak"], "output_idle": out["idle"],
			})
		}
		sort.Slice(rows, func(i, j int) bool { return rows[i]["model"].(string) < rows[j]["model"].(string) })
	}
	daysSince := -1
	if active != nil && active.VerifiedAt != "" {
		if d, err := time.ParseInLocation("2006-01-02", active.VerifiedAt, cst); err == nil {
			daysSince = int(ts.In(cst).Sub(d).Hours() / 24)
		}
	}
	effFrom := ""
	if active != nil {
		effFrom = active.EffectiveFrom
	}
	return map[string]any{
		"currency":              table.Currency,
		"money_unit":            "元",
		"versions":              versions,
		"active":                active,
		"is_peak_now":           pricingIsPeak(ts, active),
		"has_override":          over,
		"override_raw":          pricingOverrideRaw(),
		"missing_holiday_years": missing,
		"stale_after_days":      90,
		"aliases":               table.ModelAliases,
		"priced_models":         priced,
		"peak":                  peak,
		"effective_from":        effFrom,
		"days_since_checked":    daysSince,
		"models":                rows,
	}
}

func sortStrings(s []string) {
	for i := 1; i < len(s); i++ {
		for j := i; j > 0 && s[j] < s[j-1]; j-- {
			s[j], s[j-1] = s[j-1], s[j]
		}
	}
}
