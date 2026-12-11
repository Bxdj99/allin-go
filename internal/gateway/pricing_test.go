package gateway

import (
	"testing"
	"time"
)

// 北京时间周一 10:00 是高峰；周一 22:00 与周六都是空闲。
func TestPricingPeakBands(t *testing.T) {
	loc := time.FixedZone("CST", 8*3600)
	mon10 := time.Date(2026, 12, 7, 10, 0, 0, 0, loc)
	mon22 := time.Date(2026, 12, 7, 22, 0, 0, 0, loc)
	sat10 := time.Date(2026, 12, 12, 10, 0, 0, 0, loc)
	peak, ok := estimateCostYuan("deepseek-v4.1-flash", 1_000_000, 0, 0, false, mon10)
	if !ok || peak <= 0 {
		t.Fatalf("高峰估价失败 peak=%v ok=%v", peak, ok)
	}
	idle1, _ := estimateCostYuan("deepseek-v4.1-flash", 1_000_000, 0, 0, false, mon22)
	idle2, _ := estimateCostYuan("deepseek-v4.1-flash", 1_000_000, 0, 0, false, sat10)
	if idle1 >= peak || idle2 >= peak {
		t.Fatalf("空闲价应低于高峰：peak=%v mon22=%v sat=%v", peak, idle1, idle2)
	}
	if idle1 != idle2 {
		t.Fatalf("周末与工作日晚间同为空闲价：%v vs %v", idle1, idle2)
	}
}

func TestPricingCacheHitCheaper(t *testing.T) {
	loc := time.FixedZone("CST", 8*3600)
	noon := time.Date(2026, 12, 7, 13, 0, 0, 0, loc) // 午间空闲
	hit, ok := estimateCostYuan("deepseek-v4.1-flash", 1_000_000, 0, 1_000_000, true, noon)
	if !ok {
		t.Fatal("命中价未收录")
	}
	miss, _ := estimateCostYuan("deepseek-v4.1-flash", 1_000_000, 0, 0, true, noon)
	if hit >= miss {
		t.Fatalf("命中价应低于未命中：hit=%v miss=%v", hit, miss)
	}
}

func TestPricingUnknownModel(t *testing.T) {
	if _, ok := estimateCostYuan("some-nonexistent-model", 100, 100, 0, false, time.Now()); ok {
		t.Fatal("未收录模型不应给出估价")
	}
}

func TestPricingModelAliases(t *testing.T) {
	now := time.Now()
	a, okA := estimateCostYuan("deepseek-v4.1-flash", 1000, 100, 0, false, now)
	b, okB := estimateCostYuan("deepseek-flash", 1000, 100, 0, false, now)
	if !okA || !okB || a != b {
		t.Fatalf("别名应映射到同一价目：%v/%v vs %v/%v", a, okA, b, okB)
	}
}
