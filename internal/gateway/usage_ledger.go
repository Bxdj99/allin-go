package gateway

import (
	"bufio"
	"context"
	"encoding/json"
	"errors"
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
	// ClientGone 表示客户端主动断开；它不算失败，单独计数。
	ClientGone bool    `json:"clientGone,omitempty"`
	Status     int     `json:"status,omitempty"`
	In         int     `json:"in,omitempty"`
	Out        int     `json:"out,omitempty"`
	// UsageKnown 表示上游确实上报了 usage；false 时 In/Out 的 0 是「未知」，
	// 不能当成「确定没花钱」。
	UsageKnown bool `json:"usageKnown,omitempty"`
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
	Requests int64
	Failures int64
	// Canceled 是客户端主动断开的请求数：既不算成功，也不算上游失败。
	Canceled int64
	// UnknownUsage 是成功但上游没报 usage 的请求数。
	UnknownUsage int64
	Fail4xx      int64
	Fail5xx      int64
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
		if e.ClientGone {
			a.Canceled++
		} else {
			a.Failures++
			if e.Status >= 500 {
				a.Fail5xx++
			} else if e.Status >= 400 {
				a.Fail4xx++
			}
		}
	}
	// 旧账本没有 usageKnown 字段：有 token 的按「已知」算，
	// 只有成功且完全没 token 的才算未知。
	if e.OK && !e.UsageKnown && e.In+e.Out == 0 {
		a.UnknownUsage++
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
	a.Canceled += b.Canceled
	a.Fail4xx += b.Fail4xx
	a.Fail5xx += b.Fail5xx
	a.UnknownUsage += b.UnknownUsage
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

	// usageLedgerDegraded 表示账本当前写不进磁盘（文件打不开或刷盘失败）。
	// 面板的健康状态据此显示降级，而不是永远 ok。
	usageLedgerDegraded atomic.Bool
	usageLedgerLastErr  atomic.Value // string
)

func markLedgerDegraded(err error) {
	usageLedgerDegraded.Store(true)
	if err != nil {
		usageLedgerLastErr.Store(err.Error())
	}
}

func markLedgerHealthy() {
	usageLedgerDegraded.Store(false)
	usageLedgerLastErr.Store("")
}

// ledgerHealthDetail 返回账本降级原因（空表示正常）。
func ledgerHealthDetail() string {
	if !usageLedgerDegraded.Load() {
		return ""
	}
	if v, ok := usageLedgerLastErr.Load().(string); ok && v != "" {
		return "账本未落盘：" + v
	}
	return "账本未落盘"
}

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
				// 写失败也标脏：让周期 flush 有机会重试/暴露错误，
				// 不能静默地把「内存里有、盘上没有」当成已保存。
				usageLedgerDirty = true
				markLedgerDegraded(err)
				log.Printf("[USAGE-LEDGER] 写入失败: %v", err)
			} else {
				usageLedgerDirty = true
			}
		}
	} else {
		// 文件没打开：事件只在内存里，必须暴露为降级状态。
		usageLedgerDirty = true
		markLedgerDegraded(errors.New("账本文件未打开"))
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
	writeOK := terr == nil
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
		if writeOK {
			var werr error
			if changed {
				b, _ := json.Marshal(updated)
				_, werr = tmp.Write(append(b, '\n'))
			} else {
				_, werr = tmp.Write(append(append([]byte{}, line...), '\n'))
			}
			if werr != nil {
				log.Printf("[USAGE-LEDGER] 清理写回失败，保留原账本: %v", werr)
				writeOK = false
			}
		}
	}
	scanErr := sc.Err()
	_ = f.Close()
	// 扫描或写回任一步失败都不能替换正式文件：否则部分历史会被永久裁掉。
	if terr != nil || scanErr != nil || !writeOK {
		_ = tmp.Close()
		_ = os.Remove(tmpPath)
		log.Printf("[USAGE-LEDGER] 启动清理中止（scan=%v write=%v），原文件保持不变", scanErr, writeOK)
	} else if err := tmp.Close(); err != nil {
		_ = os.Remove(tmpPath)
		log.Printf("[USAGE-LEDGER] 临时文件关闭失败，保留原账本: %v", err)
	} else if kept == 0 {
		_ = os.Remove(tmpPath)
	} else if err := os.Rename(tmpPath, path); err != nil {
		_ = os.Remove(tmpPath)
		log.Printf("[USAGE-LEDGER] 替换账本失败，保留原文件: %v", err)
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
		markLedgerDegraded(err)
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
		if err := usageLedgerWriter.Flush(); err != nil {
			// bufio 的错误是粘滞的：同一个 Writer 之后每次 Flush 都会返回它。
			// 必须关闭并重开文件，否则后续事件永远写不进去。
			log.Printf("[USAGE-LEDGER] 刷盘失败（重建写入器后重试）: %v", err)
			markLedgerDegraded(err)
			if usageLedgerFile != nil {
				_ = usageLedgerFile.Close()
			}
			usageLedgerFile = nil
			usageLedgerWriter = nil
			s.openUsageLedgerLocked()
			return
		}
	}
	usageLedgerDirty = false
	if usageLedgerWriter != nil {
		markLedgerHealthy()
	}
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
//
// 事务边界：打开源文件、创建独占临时文件、扫描、写回、切换内存、
// 替换正式文件全部在同一把锁内完成。任一步失败都恢复旧聚合、删掉临时文件，
// 正式账本保持不变 —— 不能出现「接口返回成功、历史却少了」。
func (s *Server) rebuildUsageLedger() (events int, days int, ok bool) {
	usageLedgerMu.Lock()
	defer usageLedgerMu.Unlock()

	if usageLedgerWriter != nil {
		if err := usageLedgerWriter.Flush(); err != nil {
			log.Printf("[USAGE-LEDGER] 重建前刷盘失败，放弃重建: %v", err)
			return 0, 0, false
		}
	}
	path := usageLedgerPath
	if path == "" {
		path = s.usageLedgerStorePath()
	}
	f, err := os.Open(path)
	if err != nil {
		return 0, 0, false
	}
	defer f.Close()
	dir := filepath.Dir(path)
	tmp, terr := os.CreateTemp(dir, ".usage-events-*.tmp")
	if terr != nil {
		log.Printf("[USAGE-LEDGER] 创建临时文件失败，放弃重建: %v", terr)
		return 0, 0, false
	}
	tmpPath := tmp.Name()

	// 备份旧聚合与最近事件；失败时恢复。
	oldDays := usageLedgerDays
	oldNext, oldCount := usageRecentNext, usageRecentCount
	usageLedgerDays = map[string]*ledgerDay{}
	usageRecentNext, usageRecentCount = 0, 0

	spans := map[string][]usageSpan{}
	writeOK := true
	parseFailures := 0
	sc := bufio.NewScanner(f)
	sc.Buffer(make([]byte, 64*1024), 8<<20)
	for sc.Scan() {
		line := strings.TrimSpace(sc.Text())
		if line == "" {
			continue
		}
		var e usageEvent
		if json.Unmarshal([]byte(line), &e) != nil {
			parseFailures++
			continue
		}
		updated, changed := applyUsageEventLocked(e)
		pushRecentEventLocked(updated)
		spans[usageDayOfMs(updated.At)] = append(spans[usageDayOfMs(updated.At)], usageSpan{start: updated.Start, end: updated.At})
		events++
		// 补算过的历史费用写回文件，避免下次重建又按新价目改一遍。
		var werr error
		if changed {
			b, _ := json.Marshal(updated)
			_, werr = tmp.Write(append(b, '\n'))
		} else {
			_, werr = tmp.WriteString(line + "\n")
		}
		if werr != nil {
			writeOK = false
			break
		}
	}
	scanErr := sc.Err()
	closeErr := tmp.Close()
	if scanErr != nil || !writeOK || closeErr != nil {
		log.Printf("[USAGE-LEDGER] 重建中止（scan=%v write=%v close=%v），保留旧账本",
			scanErr, writeOK, closeErr)
		usageLedgerDays = oldDays
		usageRecentNext, usageRecentCount = oldNext, oldCount
		_ = os.Remove(tmpPath)
		return 0, 0, false
	}

	// 一行都没解析出来、但文件并非空：多半是账本损坏，
	// 不能按「全部过期」处理把原文件删掉。保留原文件并报失败。
	if events == 0 && parseFailures > 0 {
		log.Printf("[USAGE-LEDGER] 重建中止：%d 行全部解析失败，保留原账本", parseFailures)
		_ = os.Remove(tmpPath)
		usageLedgerDays = oldDays
		usageRecentNext, usageRecentCount = oldNext, oldCount
		return 0, 0, false
	}

	// 到这里新聚合完整可用，才切换写入者与正式文件。
	if usageLedgerFile != nil {
		_ = usageLedgerFile.Close()
		usageLedgerFile = nil
		usageLedgerWriter = nil
	}
	usageLedgerPath = path
	if events == 0 {
		_ = os.Remove(tmpPath)
		_ = os.Remove(path)
	} else if err := os.Rename(tmpPath, path); err != nil {
		log.Printf("[USAGE-LEDGER] 替换账本失败，恢复旧聚合: %v", err)
		_ = os.Remove(tmpPath)
		usageLedgerDays = oldDays
		usageRecentNext, usageRecentCount = oldNext, oldCount
		s.openUsageLedgerLocked()
		return 0, 0, false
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
	return events, days, true
}

// clearUsageLedger 清空用量账本（内存聚合 + JSONL 文件）。
//
// 旧版没有这个入口，用户点「重置计数」时账本纹丝不动，
// 却收到 ok:true，看起来像没清干净。
func (s *Server) clearUsageLedger() error {
	usageLedgerMu.Lock()
	defer usageLedgerMu.Unlock()

	if usageLedgerWriter != nil {
		_ = usageLedgerWriter.Flush()
	}
	if usageLedgerFile != nil {
		_ = usageLedgerFile.Close()
		usageLedgerFile = nil
		usageLedgerWriter = nil
	}
	path := usageLedgerPath
	if path == "" {
		path = s.usageLedgerStorePath()
	}
	if err := os.Truncate(path, 0); err != nil && !errors.Is(err, os.ErrNotExist) {
		s.openUsageLedgerLocked()
		return err
	}
	usageLedgerDays = map[string]*ledgerDay{}
	usageRecentNext, usageRecentCount = 0, 0
	usageLedgerDirty = false
	usageLedgerPath = path
	s.openUsageLedgerLocked()
	return nil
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
	return usageDaySnapshotsBetween(from, "")
}

// usageDaySnapshotsBetween 返回 [from, to] 闭区间内的快照；to 为空表示不设上限。
//
// 供自定义日期范围使用：账本只保留 90 天，范围外的日期自然没有数据。
func usageDaySnapshotsBetween(from, to string) []ledgerDaySnapshot {
	usageLedgerMu.Lock()
	defer usageLedgerMu.Unlock()
	keys := make([]string, 0, len(usageLedgerDays))
	for day := range usageLedgerDays {
		if day < from {
			continue
		}
		if to != "" && day > to {
			continue
		}
		keys = append(keys, day)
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
