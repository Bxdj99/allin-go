package gateway

import (
	"context"
	"errors"
	"sync"
	"sync/atomic"
	"testing"
)

// 一次性 code 换票只能跑一次：回调钩子和面板 poll 两条路并发进来，
// 必须共享同一个结果。这是「账号写进去了却报登录失败」的根因修复。
func TestExchangeOnceOnlyOnce(t *testing.T) {
	f := &authFlow{vendor: "codex"}
	var calls int32
	want := &authDone{name: "user@example.com"}

	exchange := func() (*authDone, error) {
		atomic.AddInt32(&calls, 1)
		return want, nil
	}

	const N = 16
	var wg sync.WaitGroup
	results := make([]*authDone, N)
	errs := make([]error, N)
	for i := 0; i < N; i++ {
		wg.Add(1)
		go func(idx int) {
			defer wg.Done()
			d, e := f.exchangeOnce(context.Background(), exchange)
			results[idx], errs[idx] = d, e
		}(i)
	}
	wg.Wait()

	if got := atomic.LoadInt32(&calls); got != 1 {
		t.Fatalf("换票应只跑 1 次，实际 %d 次", got)
	}
	for i := 0; i < N; i++ {
		if errs[i] != nil {
			t.Errorf("第 %d 条路不应有错误: %v", i, errs[i])
		}
		if results[i] != want {
			t.Errorf("第 %d 条路应拿到共享结果", i)
		}
	}
}

// 换票失败也要共享：两条路都拿到同一个错误，不会有一条误判成功。
func TestExchangeOnceSharesError(t *testing.T) {
	f := &authFlow{vendor: "raccoon"}
	var calls int32
	boom := errors.New("invalid_grant: code already used")
	exchange := func() (*authDone, error) {
		atomic.AddInt32(&calls, 1)
		return nil, boom
	}

	var wg sync.WaitGroup
	errs := make([]error, 8)
	for i := 0; i < 8; i++ {
		wg.Add(1)
		go func(idx int) {
			defer wg.Done()
			_, errs[idx] = f.exchangeOnce(context.Background(), exchange)
		}(i)
	}
	wg.Wait()

	if got := atomic.LoadInt32(&calls); got != 1 {
		t.Fatalf("换票应只跑 1 次，实际 %d 次", got)
	}
	for i, e := range errs {
		if !errors.Is(e, boom) {
			t.Errorf("第 %d 条路应拿到共享错误, got %v", i, e)
		}
	}
}

// authVendorNames 必须从 map 动态生成，不能漏掉 doubao-work / loomy / zcode。
func TestAuthVendorNamesComplete(t *testing.T) {
	names := authVendorNames()
	want := map[string]bool{
		"antigravity": true, "catpaw": true, "cline": true, "codex": true,
		"minimax": true, "qoder": true, "raccoon": true, "wenxin": true,
		"doubao-work": true, "loomy": true, "zcode": true,
	}
	got := map[string]bool{}
	for _, n := range names {
		got[n] = true
	}
	for n := range want {
		if !got[n] {
			t.Errorf("authVendorNames 漏了 %s", n)
		}
	}
	if len(names) != len(want) {
		t.Errorf("数量不对: got %d want %d (%v)", len(names), len(want), names)
	}
}
