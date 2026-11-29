package provider

import (
	"errors"
	"fmt"
	"net"
	"testing"
)

// 只有「发送前阶段 + 0 字节」才判 NOT_EXECUTED。
func TestRefreshExecutionOf(t *testing.T) {
	cases := []struct {
		stage   RefreshStage
		written int64
		want    RefreshExecution
	}{
		{StageNotStarted, 0, ExecNotExecuted},
		{StageNotConnected, 0, ExecNotExecuted},
		// 矛盾证据：说没连上却写了字节 → 必须判 UNKNOWN
		{StageNotConnected, 10, ExecUnknown},
		{StageNotStarted, 5, ExecUnknown},
		// 写入之后一律 UNKNOWN
		{StageWriting, 0, ExecUnknown},
		{StageWriting, 100, ExecUnknown},
		{StageWritten, 100, ExecUnknown},
		{StageReadingStatus, 100, ExecUnknown},
		{StageReadingBody, 100, ExecUnknown},
		{StageUnspecified, -1, ExecUnknown},
	}
	for _, c := range cases {
		if got := RefreshExecutionOf(c.stage, c.written); got != c.want {
			t.Errorf("stage=%s written=%d 应为 %s，实际 %s",
				c.stage, c.written, c.want, got)
		}
	}
}

// 未声明的失败必须 fail-closed 判 UNKNOWN。
func TestWrapRefreshFailureFailsClosed(t *testing.T) {
	f := WrapRefreshFailure(errors.New("some random error"))
	if f.Execution() != ExecUnknown {
		t.Errorf("未声明的失败应判 UNKNOWN，实际 %s", f.Execution())
	}
	if f.ProvablyNotExecuted() {
		t.Error("未声明的失败绝不能判「确定没发出」")
	}
	if f.Declared {
		t.Error("未声明的失败 Declared 应为 false")
	}
}

// 只有确定没发出才允许释放一次性围栏。
func TestReleasesRefreshReservation(t *testing.T) {
	notSent, _ := NewRefreshNotSent(StageNotConnected, 100, "dial failed", nil)
	if !ReleasesRefreshReservation(notSent) {
		t.Error("确定没发出应允许释放围栏")
	}

	unknown := WrapRefreshFailure(errors.New("boom"))
	if ReleasesRefreshReservation(unknown) {
		t.Error("结果未知绝不能释放围栏")
	}

	if ReleasesRefreshReservation(errors.New("plain error")) {
		t.Error("普通错误不该释放围栏")
	}
	if ReleasesRefreshReservation(nil) {
		t.Error("nil 不该释放围栏")
	}
}

// DNS 失败要能判成 NOT_CONNECTED。
func TestClassifyRefreshDNS(t *testing.T) {
	f := ClassifyRefreshTransportError(&net.DNSError{Err: "no such host", Name: "api.x.com"})
	if f == nil {
		t.Fatal("应返回失败")
	}
	if !f.ProvablyNotExecuted() {
		t.Errorf("DNS 失败应判确定没发出，实际 %s（%s）", f.Execution(), f.Diagnostic())
	}
}

// 拨号失败要能判成 NOT_CONNECTED。
func TestClassifyRefreshDialError(t *testing.T) {
	err := &net.OpError{Op: "dial", Net: "tcp", Err: errors.New("connection refused")}
	f := ClassifyRefreshTransportError(err)
	if !f.ProvablyNotExecuted() {
		t.Errorf("拨号失败应判确定没发出，实际 %s", f.Execution())
	}
}

// 读超时不能判成「没发出」—— 请求可能已经写出去了。
func TestClassifyRefreshReadTimeoutIsUnknown(t *testing.T) {
	f := ClassifyRefreshTransportError(errors.New("read tcp: i/o timeout"))
	if f.ProvablyNotExecuted() {
		t.Error("读超时不能判确定没发出")
	}
}

// 诊断信息不能含凭据，只有阶段和字节数。
func TestRefreshDiagnosticNoCredential(t *testing.T) {
	f, _ := NewRefreshUnknown(StageWriting, 50, 100, "secret-token-abc", nil)
	d := f.Diagnostic()
	if contains(d, "secret-token-abc") {
		t.Errorf("诊断信息不该含凭据，实际 %q", d)
	}
	if !contains(d, "stage=writing") || !contains(d, "50/100") {
		t.Errorf("诊断信息应含阶段与字节数，实际 %q", d)
	}
}

// 构造器要拒绝错误的阶段组合。
func TestRefreshConstructorsValidate(t *testing.T) {
	if _, err := NewRefreshNotSent(StageWriting, 100, "x", nil); err == nil {
		t.Error("NewRefreshNotSent 应拒绝非发送前阶段")
	}
	if _, err := NewRefreshUnknown(StageNotConnected, 0, 100, "x", nil); err == nil {
		t.Error("NewRefreshUnknown 应拒绝发送前阶段")
	}
}

// 已包装过的失败不应重复包装。
func TestWrapRefreshFailureIdempotent(t *testing.T) {
	orig, _ := NewRefreshNotSent(StageNotStarted, 100, "x", nil)
	wrapped := WrapRefreshFailure(orig)
	if wrapped != orig {
		t.Error("已包装的失败应原样返回")
	}
}

// errors.Is 要能穿透包装。
func TestRefreshFailureUnwrap(t *testing.T) {
	inner := errors.New("inner cause")
	f, _ := NewRefreshUnknown(StageWriting, 10, 20, "outer", inner)
	if !errors.Is(f, inner) {
		t.Error("Unwrap 应让 errors.Is 找到内层错误")
	}
	// fmt.Errorf 包装后也要能识别
	wrapped := fmt.Errorf("wrap: %w", f)
	if !errors.Is(wrapped, inner) {
		t.Error("多层包装后 errors.Is 仍应找到内层")
	}
}
