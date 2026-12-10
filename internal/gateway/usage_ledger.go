package gateway

import (
	"bufio"
	"context"
	"encoding/json"
	"log"
	"os"
	"path/filepath"
	"sort"
	"strings"
	"sync"
	"sync/atomic"
	"time"
)

// 逐请求用量账本。
//
// 为什么需要它：原 usageTable / usageDaily 只按「供应商/模型」累计，而且只
// 保留 7 天、重启归零；拿不到 Key 维度、账号-模型维度、分钟级并发/RPM，
// 也做不了「按时间范围对账」。这里把每次请求记成一条事件，落盘 JSONL，
// 内存里只维护按天聚合与最近几分钟的环形缓冲，内存占用不随历史线性增长。
const (
	usageLedgerRetentionDays = 90
	usageLedgerFileName      = "usage-events.jsonl"
	usageRecentCap           = 4096
)

type usageEvent struct {
	// At / Start 都是毫秒时间戳。Start 用于算并发跨度。
	At         int64   `json:"at"`
	Start      int64   `json:"start"`
	Provider   string  `json:"provider,omitempty"`
	Account    string  `json:"account,omitempty"`
	Model      string  `json:"model,omitempty"`
	KeyID      string  `json:"keyId,omitempty"`
	OK         bool    `json:"ok"`
	Status     int     `json:"status,omitempty"`
	In         int     `json:"in,omitempty"`
	Out        int     `json:"out,omitempty"`
	CacheRead  int64   `json:"cacheRead,omitempty"`
	CacheWrite int64   `json:"cacheWrite,omitempty"`
	CacheKnown bool    `json:"cacheKnown,omitempty"`
	Credit     float64 `json:"credit,omitempty"`
	CostYuan   float64 `json:"costYuan,omitempty"`
	CostKnown  bool    `json:"costKnown,omitempty"`
	LatencyMS  int64   `json:"latencyMs,omitempty"`
	Stream     bool    `json:"stream,omitempty"`
}

type ledgerAgg struct {
	Requests   int64
	Failures   int64
	Fail4xx    int64
	Fail5xx    int64
	In         int64
	Out        int64
	CacheRead  int64
	CacheWrite int64
	CacheKnown int64
	Credit     float64
	CostYuan   float64
	CostN      int64
	// Unpriced 是「确实产生了 token、但价目表没收录」的请求数。
	// 按事件累计，避免用「总请求数 - 已计价数」把无 token 的失败也算进去。
	Unpriced  int64
	LatencyMS int64
	LatencyN  int64
}

func (a *ledgerAgg) add(e usageEvent) {
	if a == nil {
		return
	}
	a.Requests++
	if !e.OK {
		a.Failures++
		if e.Status >= 500 {
			a.Fail5xx++
		} else if e.Status >= 400 {
			a.Fail4xx++
		}
	}
	a.In += int64(e.In)
	a.Out += int64(e.Out)
	a.CacheRead += e.CacheRead
	a.CacheWrite += e.CacheWrite
	if e.CacheKnown {
		a.CacheKnown++
	}
	a.Credit += e.Credit
	a.CostYuan += e.CostYuan
	if e.CostKnown {
		a.CostN++
	} else if e.In+e.Out > 0 {
		a.Unpriced++
	}
	if e.LatencyMS > 0 {
		a.LatencyMS += e.LatencyMS
		a.LatencyN++
	}
}

func (a *ledgerAgg) merge(b *ledgerAgg) {
	if a == nil || b == nil {
		return
	}
	a.Requests += b.Requests
	a.Failures += b.Failures
	a.Fail4xx += b.Fail4xx
	a.Fail5xx += b.Fail5xx
	a.In += b.In
	a.Out += b.Out
	a.CacheRead += b.CacheRead
	a.CacheWrite += b.CacheWrite
	a.CacheKnown += b.CacheKnown
	a.Credit += b.Credit
	a.CostYuan += b.CostYuan
	a.CostN += b.CostN
	a.Unpriced += b.Unpriced
	a.LatencyMS += b.LatencyMS
	a.LatencyN += b.LatencyN
}

type ledgerDay struct {
	Day            string
	Total          ledgerAgg
	ByModel        map[string]*ledgerAgg
	ByKey          map[string]*ledgerAgg
	ByAccount      map[string]*ledgerAgg
	ByAccountModel map[string]*ledgerAgg
	ByProvider     map[string]*ledgerAgg
	Hourly         [24]ledgerAgg
	// MinuteRPM 按当天第几分钟记请求完成数；PeakRPM 是当天的分钟峰值。
	MinuteRPM       map[int]int
	PeakRPM         int
	PeakConcurrency int
}

var (
	usageLedgerMu     sync.Mutex
	usageLedgerDays   = map[string]*ledgerDay{}
	usageLedgerPath   string
	usageLedgerFile   *os.File
	usageLedgerWriter *bufio.Writer
	usageLedgerDirty  bool

	usageRecentRing  [usageRecentCap]usageEvent
	usageRecentNext  int
	usageRecentCount int

	usageInflight     atomic.Int64
	usageInflightPeak atomic.Int64
)

func usageMsNow() int64 { return time.Now().UnixMilli() }

func usageDayOfMs(ms int64) string {
	return time.UnixMilli(ms).Format("2006-01-02")
}

func ledgerDayForLocked(ms int64) *ledgerDay {
	day := usageDayOfMs(ms)
	d := usageLedgerDays[day]
	if d == nil {
		d = &ledgerDay{
			Day:            day,
			ByModel:        map[string]*ledgerAgg{},
			ByKey:          map[string]*ledgerAgg{},
			ByAccount:      map[string]*ledgerAgg{},
			ByAccountModel: map[string]*ledgerAgg{},
			ByProvider:     map[string]*ledgerAgg{},
			MinuteRPM:      map[int]int{},
		}
		usageLedgerDays[day] = d
	}
	return d
}

func aggFor(m map[string]*ledgerAgg, k string) *ledgerAgg {
	a := m[k]
	if a == nil {
		a = &ledgerAgg{}
		m[k] = a
	}
	return a
}

// applyUsageEventLocked 把事件计入内存聚合，并返回补算后的事件。
// changed 表示费用字段被补算过，调用方应在写回账本时持久化新值——
// 否则重启/重建时会按当时的价目重算，同一笔历史金额会来回变。
func applyUsageEventLocked(e usageEvent) (usageEvent, bool) {
	changed := false
	if e.At == 0 {
		e.At = usageMsNow()
	}
	if e.Start == 0 || e.Start > e.At {
		e.Start = e.At
	}
	if e.Provider == "" {
		e.Provider = "unknown"
	}
	if e.Model == "" {
		e.Model = "unknown"
	}
	// 旧账本（价目功能上线前写入）没有 cost 字段：读取/重建时按事件自己的
	// 时间戳补算一次，这样历史用量也能显示「按官方价估算」，而不是只有新请求
	// 才有费用。新事件在写入前已经算过，CostKnown=true，不会重复计算。
	if !e.CostKnown && e.In+e.Out > 0 {
		if cost, ok := estimateCostYuan(e.Model, e.In, e.Out, e.CacheRead, e.CacheKnown, time.UnixMilli(e.At)); ok {
			e.CostYuan = cost
			e.CostKnown = true
			changed = true
		}
	}
	d := ledgerDayForLocked(e.At)
	d.Total.add(e)
	aggFor(d.ByModel, e.Model).add(e)
	aggFor(d.ByKey, e.KeyID).add(e)
	accKey := e.Provider + "\x00" + e.Account
	aggFor(d.ByAccount, accKey).add(e)
	aggFor(d.ByAccountModel, accKey+"\x00"+e.Model).add(e)
	aggFor(d.ByProvider, e.Provider).add(e)

	hour := time.UnixMilli(e.At).Hour()
	d.Hourly[hour].add(e)

	minute := time.UnixMilli(e.At).Hour()*60 + time.UnixMilli(e.At).Minute()
	d.MinuteRPM[minute]++
	if d.MinuteRPM[minute] > d.PeakRPM {
		d.PeakRPM = d.MinuteRPM[minute]
	}
	if cur := int(usageInflight.Load()); cur > d.PeakConcurrency {
		d.PeakConcurrency = cur
	}
	return e, changed
}

func pushRecentEventLocked(e usageEvent) {
	usageRecentRing[usageRecentNext] = e
	usageRecentNext = (usageRecentNext + 1) % usageRecentCap
	if usageRecentCount < usageRecentCap {
		usageRecentCount++
	}
}

// recordUsageEvent 由 usageCtx.record 调用：更新内存统计并追加到 JSONL。
func recordUsageEvent(e usageEvent) {
	if e.At == 0 {
		e.At = usageMsNow()
	}
	if e.Start == 0 || e.Start > e.At {
		e.Start = e.At
	}
	usageLedgerMu.Lock()
	_, _ = applyUsageEventLocked(e)
	pushRecentEventLocked(e)
	if usageLedgerWriter != nil {
		if b, err := json.Marshal(e); err == nil {
			if _, err := usageLedgerWriter.Write(append(b, '\n')); err != nil {
				log.Printf("[USAGE-LEDGER] 写入失败: %v", err)
			} else {
				usageLedgerDirty = true
			}
		}
	}
	usageLedgerMu.Unlock()
}

// usageLedgerStorePath 返回账本文件路径（与配置文件同目录）。
func (s *Server) usageLedgerStorePath() string {
	dir := filepath.Dir(s.store.Path())
	if dir == "" || dir == "." {
		return usageLedgerFileName
	}
	return filepath.Join(dir, usageLedgerFileName)
}

// loadUsageLedger 启动时读取 JSONL，重建按天聚合与最近事件。
// 同时把超过保留期的行裁掉，避免文件无限增长。
func (s *Server) loadUsageLedger() {
	path := s.usageLedgerStorePath()
	usageLedgerMu.Lock()
	defer usageLedgerMu.Unlock()

	if usageLedgerFile != nil {
		_ = usageLedgerWriter.Flush()
		_ = usageLedgerFile.Close()
		usageLedgerFile = nil
		usageLedgerWriter = nil
	}
	usageLedgerPath = path
	usageLedgerDays = map[string]*ledgerDay{}
	usageRecentNext, usageRecentCount = 0, 0

	f, err := os.Open(path)
	if err != nil {
		// 首次运行没有文件：直接打开追加句柄
		s.openUsageLedgerLocked()
		return
	}
	tmpPath := path + ".tmp"
	tmp, terr := os.OpenFile(tmpPath, os.O_CREATE|os.O_TRUNC|os.O_WRONLY, 0o600)
	cutoff := time.Now().AddDate(0, 0, -usageLedgerRetentionDays).UnixMilli()
	kept := 0
	spans := map[string][]usageSpan{}
	sc := bufio.NewScanner(f)
	sc.Buffer(make([]byte, 64*1024), 8<<20)
	for sc.Scan() {
		line := sc.Bytes()
		if len(strings.TrimSpace(string(line))) == 0 {
			continue
		}
		var e usageEvent
		if json.Unmarshal(line, &e) != nil {
			continue
		}
		if e.At < cutoff {
			continue
		}
		kept++
		updated, changed := applyUsageEventLocked(e)
		pushRecentEventLocked(updated)
		spans[usageDayOfMs(updated.At)] = append(spans[usageDayOfMs(updated.At)], usageSpan{start: updated.Start, end: updated.At})
		if terr == nil {
			if changed {
				b, _ := json.Marshal(updated)
				_, _ = tmp.Write(append(b, '\n'))
			} else {
				_, _ = tmp.Write(append(append([]byte{}, line...), '\n'))
			}
		}
	}
	_ = f.Close()
	if terr == nil {
		_ = tmp.Close()
		if kept == 0 {
			_ = os.Remove(tmpPath)
		} else {
			_ = os.Rename(tmpPath, path)
		}
	} else {
		_ = os.Remove(tmpPath)
	}
	// 重建历史并发峰值：按天做扫描线。
	for day, list := range spans {
		if d := usageLedgerDays[day]; d != nil {
			if peak := maxSpanOverlap(list); peak > d.PeakConcurrency {
				d.PeakConcurrency = peak
			}
		}
	}
	s.openUsageLedgerLocked()
}

func (s *Server) openUsageLedgerLocked() {
	f, err := os.OpenFile(usageLedgerPath, os.O_CREATE|os.O_WRONLY|os.O_APPEND, 0o600)
	if err != nil {
		log.Printf("[USAGE-LEDGER] 打开失败: %v", err)
		return
	}
	usageLedgerFile = f
	usageLedgerWriter = bufio.NewWriterSize(f, 64*1024)
}

type usageSpan struct{ start, end int64 }

func maxSpanOverlap(spans []usageSpan) int {
	if len(spans) == 0 {
		return 0
	}
	sort.Slice(spans, func(i, j int) bool { return spans[i].start < spans[j].start })
	// 端点事件：start +1，end -1；同一毫秒结束与开始按半开区间处理。
	events := make([]struct {
		at int64
		d  int
	}, 0, len(spans)*2)
	for _, sp := range spans {
		events = append(events, struct {
			at int64
			d  int
		}{sp.start, 1})
		events = append(events, struct {
			at int64
			d  int
		}{sp.end, -1})
	}
	sort.Slice(events, func(i, j int) bool {
		if events[i].at == events[j].at {
			return events[i].d < events[j].d
		}
		return events[i].at < events[j].at
	})
	cur, peak := 0, 0
	for _, ev := range events {
		cur += ev.d
		if cur > peak {
			peak = cur
		}
	}
	return peak
}

func (s *Server) flushUsageLedger() {
	usageLedgerMu.Lock()
	defer usageLedgerMu.Unlock()
	if usageLedgerWriter != nil {
		_ = usageLedgerWriter.Flush()
	}
	usageLedgerDirty = false
}

func (s *Server) startUsageLedgerSaver(ctx context.Context) {
	go func() {
		t := time.NewTicker(3 * time.Second)
		defer t.Stop()
		for {
			select {
			case <-ctx.Done():
				s.flushUsageLedger()
				return
			case <-t.C:
				s.flushUsageLedger()
			}
		}
	}()
}

// rebuildUsageLedger 从落盘 JSONL 重算全部内存聚合。repair 与 rebuild 共用。
func (s *Server) rebuildUsageLedger() (events int, days int) {
	s.flushUsageLedger()
	path := usageLedgerPath
	if path == "" {
		path = s.usageLedgerStorePath()
	}
	// 先打开源文件和临时文件，再清空内存。打不开时保留旧聚合，
	// 不要出现「接口报成功、面板却空了」。
	f, err := os.Open(path)
	if err != nil {
		return 0, 0
	}
	defer f.Close()
	tmpPath := path + ".tmp"
	tmp, terr := os.Create(tmpPath)
	if terr != nil {
		return 0, 0
	}
	defer tmp.Close()

	usageLedgerMu.Lock()
	defer usageLedgerMu.Unlock()
	// 整个重放期间持锁：新事件会排在后面，写回后继续追加到新文件，
	// 不会出现「重放扫描不到、清空后也没了」的窗口。
	if usageLedgerWriter != nil {
		_ = usageLedgerWriter.Flush()
	}
	if usageLedgerFile != nil {
		_ = usageLedgerFile.Close()
		usageLedgerFile = nil
		usageLedgerWriter = nil
	}
	usageLedgerPath = path
	usageLedgerDays = map[string]*ledgerDay{}
	usageRecentNext, usageRecentCount = 0, 0

	spans := map[string][]usageSpan{}
	sc := bufio.NewScanner(f)
	sc.Buffer(make([]byte, 64*1024), 8<<20)
	for sc.Scan() {
		line := strings.TrimSpace(sc.Text())
		if line == "" {
			continue
		}
		var e usageEvent
		if json.Unmarshal([]byte(line), &e) != nil {
			continue
		}
		updated, changed := applyUsageEventLocked(e)
		pushRecentEventLocked(updated)
		spans[usageDayOfMs(updated.At)] = append(spans[usageDayOfMs(updated.At)], usageSpan{start: updated.Start, end: updated.At})
		events++
		// 补算过的历史费用写回文件，避免下次重建又按新价目改一遍。
		if changed {
			b, _ := json.Marshal(updated)
			_, _ = tmp.Write(append(b, '\n'))
		} else {
			_, _ = tmp.WriteString(line + "\n")
		}
	}
	_ = tmp.Close()
	if events == 0 {
		_ = os.Remove(tmpPath)
	} else if err := os.Rename(tmpPath, path); err != nil {
		_ = os.Remove(tmpPath)
	}
	s.openUsageLedgerLocked()
	for day, list := range spans {
		if d := usageLedgerDays[day]; d != nil {
			if peak := maxSpanOverlap(list); peak > d.PeakConcurrency {
				d.PeakConcurrency = peak
			}
		}
	}
	days = len(usageLedgerDays)
	return events, days
}

// usageRecentSnapshot 返回最近 sinceMs 之后完成的事件（时间升序）。
func usageRecentSnapshot(sinceMs int64) []usageEvent {
	usageLedgerMu.Lock()
	defer usageLedgerMu.Unlock()
	if usageRecentCount == 0 {
		return nil
	}
	out := make([]usageEvent, 0, usageRecentCount)
	start := usageRecentNext - usageRecentCount
	if start < 0 {
		start += usageRecentCap
	}
	for i := 0; i < usageRecentCount; i++ {
		e := usageRecentRing[(start+i)%usageRecentCap]
		if e.At >= sinceMs {
			out = append(out, e)
		}
	}
	sort.Slice(out, func(i, j int) bool { return out[i].At < out[j].At })
	return out
}

// usageDaySnapshot 返回范围内按日期升序的快照（拷贝聚合，避免持锁做查询）。
type ledgerDaySnapshot struct {
	Day             string
	Total           ledgerAgg
	ByModel         map[string]*ledgerAgg
	ByKey           map[string]*ledgerAgg
	ByAccount       map[string]*ledgerAgg
	ByAccountModel  map[string]*ledgerAgg
	ByProvider      map[string]*ledgerAgg
	Hourly          [24]ledgerAgg
	PeakRPM         int
	PeakConcurrency int
}

func usageDaySnapshots(days int) []ledgerDaySnapshot {
	if days < 1 {
		days = 1
	}
	if days > usageLedgerRetentionDays {
		days = usageLedgerRetentionDays
	}
	from := time.Now().AddDate(0, 0, -(days - 1)).Format("2006-01-02")
	usageLedgerMu.Lock()
	defer usageLedgerMu.Unlock()
	keys := make([]string, 0, len(usageLedgerDays))
	for day := range usageLedgerDays {
		if day >= from {
			keys = append(keys, day)
		}
	}
	sort.Strings(keys)
	out := make([]ledgerDaySnapshot, 0, len(keys))
	for _, day := range keys {
		d := usageLedgerDays[day]
		snap := ledgerDaySnapshot{
			Day: d.Day, Total: d.Total, Hourly: d.Hourly,
			PeakRPM: d.PeakRPM, PeakConcurrency: d.PeakConcurrency,
			ByModel: map[string]*ledgerAgg{}, ByKey: map[string]*ledgerAgg{},
			ByAccount: map[string]*ledgerAgg{}, ByAccountModel: map[string]*ledgerAgg{},
			ByProvider: map[string]*ledgerAgg{},
		}
		for k, v := range d.ByModel {
			snap.ByModel[k] = cloneLedgerAgg(v)
		}
		for k, v := range d.ByKey {
			snap.ByKey[k] = cloneLedgerAgg(v)
		}
		for k, v := range d.ByAccount {
			snap.ByAccount[k] = cloneLedgerAgg(v)
		}
		for k, v := range d.ByAccountModel {
			snap.ByAccountModel[k] = cloneLedgerAgg(v)
		}
		for k, v := range d.ByProvider {
			snap.ByProvider[k] = cloneLedgerAgg(v)
		}
		out = append(out, snap)
	}
	return out
}

func cloneLedgerAgg(a *ledgerAgg) *ledgerAgg {
	if a == nil {
		return &ledgerAgg{}
	}
	b := *a
	return &b
}
