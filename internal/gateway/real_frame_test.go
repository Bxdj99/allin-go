package gateway

import (
	"os"
	"testing"
)

func TestRealWorkBuddyFrame(t *testing.T) {
	raw, err := os.ReadFile("testdata/workbuddy_stream_frame.json")
	if err != nil {
		t.Skip("缺少样本帧")
	}
	u := usageFromEvent(raw)
	t.Logf("解析: In=%d Out=%d Total=%d CacheRead=%d(has=%v)",
		u.In, u.Out, u.Total, u.CacheRead, u.hasCacheRead)
	t.Logf("empty=%v HasCacheInfo=%v", u.empty(), u.HasCacheInfo())
	if u.In == 0 {
		t.Fatal("输入 token 解析为 0 —— onSpent/onCacheRate 会全部失效")
	}
	if rate, ok := u.CacheHitRate(); ok {
		t.Logf("命中率=%.1f%%", rate*100)
	} else {
		t.Log("命中率未知")
	}
	t.Logf("估算消耗=%.4f 分", estimateCreditSpent(u))
}
