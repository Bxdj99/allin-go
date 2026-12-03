package gateway

import (
	"testing"
	"time"
)

func TestFailDisableRestingAndExpire(t *testing.T) {
	tbl := &failDisableTable{entries: map[string]*failDisableEntry{}}
	if tbl.resting("g1", "p", "m") {
		t.Fatal("空表不应判定禁用")
	}
	tbl.put("g1", "p", "m", time.Hour, 429, "额度耗尽")
	if !tbl.resting("g1", "p", "m") {
		t.Fatal("登记后应判定禁用")
	}
	// 其它组不受影响
	if tbl.resting("g2", "p", "m") {
		t.Fatal("不同组不应互相影响")
	}
	// 裸调用（groupID 为空）应能命中组内的禁用
	if !tbl.resting("", "p", "m") {
		t.Fatal("裸调用应命中组内已禁用的目标")
	}
}

func TestFailDisableExpiry(t *testing.T) {
	tbl := &failDisableTable{entries: map[string]*failDisableEntry{}}
	// 直接写一条已过期的
	key := failDisableKey("g1", "p", "m")
	tbl.entries[key] = &failDisableEntry{
		Key: key, ProviderID: "p", Model: "m", GroupID: "g1",
		Since: time.Now().Add(-2 * time.Hour),
		Until: time.Now().Add(-time.Hour),
	}
	if tbl.resting("g1", "p", "m") {
		t.Fatal("过期条目不应判定禁用")
	}
	if _, ok := tbl.entries[key]; ok {
		t.Fatal("过期条目应被顺手清掉")
	}
}

func TestFailDisableHitsAndClear(t *testing.T) {
	tbl := &failDisableTable{entries: map[string]*failDisableEntry{}}
	tbl.put("g", "p", "m", time.Hour, 429, "第一次")
	tbl.put("g", "p", "m", time.Hour, 429, "第二次")
	list := tbl.list()
	if len(list) != 1 {
		t.Fatalf("同一目标应只有一条记录，got %d", len(list))
	}
	if list[0].Hits != 2 {
		t.Fatalf("Hits 应累加到 2，got %d", list[0].Hits)
	}
	if list[0].Reason != "第二次" {
		t.Fatalf("Reason 应是最新一次，got %q", list[0].Reason)
	}
	key := failDisableKey("g", "p", "m")
	if !tbl.clear(key) {
		t.Fatal("clear 应返回 true")
	}
	if tbl.resting("g", "p", "m") {
		t.Fatal("clear 后不应再禁用")
	}
}

func TestFailDisableClearAll(t *testing.T) {
	tbl := &failDisableTable{entries: map[string]*failDisableEntry{}}
	tbl.put("g1", "p", "m1", time.Hour, 429, "x")
	tbl.put("g2", "p", "m2", time.Hour, 500, "y")
	if len(tbl.list()) != 2 {
		t.Fatal("应有 2 条")
	}
	tbl.clearAll()
	if len(tbl.list()) != 0 {
		t.Fatal("clearAll 后应为空")
	}
}

func TestFailDisableSweep(t *testing.T) {
	tbl := &failDisableTable{entries: map[string]*failDisableEntry{}}
	tbl.put("g", "p", "alive", time.Hour, 429, "x")
	key := failDisableKey("g", "p", "dead")
	tbl.entries[key] = &failDisableEntry{Key: key, Until: time.Now().Add(-time.Minute)}
	tbl.sweep()
	if _, ok := tbl.entries[key]; ok {
		t.Fatal("sweep 应清掉过期条目")
	}
	if len(tbl.entries) != 1 {
		t.Fatalf("未过期条目应保留，got %d", len(tbl.entries))
	}
}
