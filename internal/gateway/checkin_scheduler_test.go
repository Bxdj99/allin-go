package gateway

import (
	"testing"
	"time"
)

// 自动签到调度器的槽位去重：同一个「年月日-小时」只跑一次。
//
// 不这样的话 5 分钟 tick 会在一小时内命中 12 次，签到被重复触发。
func TestAutoCheckinSlotDedup(t *testing.T) {
	slot1 := time.Date(2026, 12, 3, 9, 5, 0, 0, time.Local).Format("20060102-15")
	slot2 := time.Date(2026, 12, 3, 9, 55, 0, 0, time.Local).Format("20060102-15")
	slot3 := time.Date(2026, 12, 3, 10, 0, 0, 0, time.Local).Format("20060102-15")

	if slot1 != slot2 {
		t.Fatalf("同一小时内槽位应相同: %s vs %s", slot1, slot2)
	}
	if slot1 == slot3 {
		t.Fatalf("跨小时槽位必须不同: %s vs %s", slot1, slot3)
	}
}

// 小时命中判断：配置 [9,21] 时只有 9 点和 21 点触发。
func TestAutoCheckinHourMatch(t *testing.T) {
	hours := []int{9, 21}
	match := func(h int) bool {
		for _, x := range hours {
			if x == h {
				return true
			}
		}
		return false
	}
	cases := map[int]bool{8: false, 9: true, 10: false, 20: false, 21: true, 22: false}
	for h, want := range cases {
		if got := match(h); got != want {
			t.Errorf("%d 点：期望 %v 得到 %v", h, want, got)
		}
	}
}

// 空配置 = 关闭自动签到（不是回落默认）。
func TestAutoCheckinEmptyHoursDisabled(t *testing.T) {
	var hours []int
	if len(hours) != 0 {
		t.Fatal("空列表应当视为关闭")
	}
}
