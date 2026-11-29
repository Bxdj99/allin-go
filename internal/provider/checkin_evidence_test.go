package provider

import (
	"errors"
	"fmt"
	"net"
	"testing"
)

// 查询阶段失败 → failed + safeToRetry=true（什么都没发出去）。
func TestEvidenceQueryFailureRetryable(t *testing.T) {
	ev := BeginCheckinEvidence()
	ev.PrepareCredential()
	ev.QueryStatus()
	res := ev.CheckinFailure(errors.New("network error"))
	if res.Outcome != CheckinFailed {
		t.Errorf("查询阶段失败应为 failed，实际 %s", res.Outcome)
	}
	if !res.SafeToRetry {
		t.Error("查询阶段失败应允许重试")
	}
	if !contains(res.Message, "未发送领取请求") {
		t.Errorf("消息应说明未发送领取，实际 %q", res.Message)
	}
}

// 领取后失败 → unknown + safeToRetry=false（绝不能重放）。
func TestEvidenceClaimFailureNotRetryable(t *testing.T) {
	ev := BeginCheckinEvidence()
	ev.PrepareCredential()
	ev.QueryStatus()
	ev.Claim()
	res := ev.CheckinFailure(errors.New("connection reset"))
	if res.Outcome != CheckinUnknown {
		t.Errorf("领取后失败应为 unknown，实际 %s", res.Outcome)
	}
	if res.SafeToRetry {
		t.Error("领取后失败绝不能允许重试")
	}
	if !contains(res.Message, "不盲目重复领取") {
		t.Errorf("消息应提示不重复领取，实际 %q", res.Message)
	}
}

// 确认阶段失败 → unknown（读失败不等于丢领取）。
func TestEvidenceConfirmFailureUnknown(t *testing.T) {
	ev := BeginCheckinEvidence()
	ev.PrepareCredential()
	ev.QueryStatus()
	ev.Claim()
	ev.Confirm()
	res := ev.CheckinFailure(errors.New("read timeout"))
	if res.Outcome != CheckinUnknown {
		t.Errorf("确认阶段失败应为 unknown，实际 %s", res.Outcome)
	}
	if res.SafeToRetry {
		t.Error("确认阶段失败不该允许重试")
	}
}

// HTTP 401/403 → auth_required，且不允许重试。
func TestEvidenceAuthRequired(t *testing.T) {
	for _, status := range []int{401, 403} {
		ev := BeginCheckinEvidence()
		ev.PrepareCredential()
		ev.Reply(status, "")
		res := ev.CheckinFailure(errors.New("unauthorized"))
		if res.Outcome != CheckinAuthRequired {
			t.Errorf("HTTP %d 应判 auth_required，实际 %s", status, res.Outcome)
		}
		if res.SafeToRetry {
			t.Errorf("HTTP %d 凭据失效不该允许重试", status)
		}
	}
}

// ErrAllowanceAuth 也要判 auth_required。
func TestEvidenceAllowanceAuth(t *testing.T) {
	ev := BeginCheckinEvidence()
	ev.PrepareCredential()
	res := ev.CheckinFailure(fmt.Errorf("wrap: %w", ErrAllowanceAuth))
	if res.Outcome != CheckinAuthRequired {
		t.Errorf("ErrAllowanceAuth 应判 auth_required，实际 %s", res.Outcome)
	}
}

// 各种传输错误要映射到正确的 reasonCode（体现在消息里）。
func TestEvidenceTransportKinds(t *testing.T) {
	cases := []struct {
		err  error
		want string
	}{
		{&net.DNSError{Err: "no such host"}, "域名解析失败"},
		{errors.New("tls: handshake failure"), "TLS 证书或握手校验失败"},
		{fmt.Errorf("read: %w", net.ErrClosed), "请求或响应解析失败"},
	}
	for _, c := range cases {
		ev := BeginCheckinEvidence()
		ev.PrepareCredential()
		res := ev.CheckinFailure(c.err)
		if !contains(res.Message, c.want) {
			t.Errorf("err=%v 消息应含 %q，实际 %q", c.err, c.want, res.Message)
		}
	}
}

// 超时要靠 net.Error 判定。
func TestEvidenceTimeout(t *testing.T) {
	ev := BeginCheckinEvidence()
	ev.PrepareCredential()
	res := ev.CheckinFailure(&fakeNetTimeout{})
	if !contains(res.Message, "请求超时") {
		t.Errorf("应判超时，实际 %q", res.Message)
	}
}

type fakeNetTimeout struct{}

func (f *fakeNetTimeout) Error() string   { return "i/o timeout" }
func (f *fakeNetTimeout) Timeout() bool   { return true }
func (f *fakeNetTimeout) Temporary() bool { return true }

// Reply 只保留纯数字业务码，HTML 一律清空。
func TestEvidenceReplySanitizesCode(t *testing.T) {
	ev := BeginCheckinEvidence()
	ev.Reply(200, "12345")
	if ev.Code != "12345" {
		t.Errorf("纯数字应保留，实际 %q", ev.Code)
	}
	ev.Reply(200, "<html>401</html>")
	if ev.Code != "" {
		t.Errorf("非纯数字应清空，实际 %q", ev.Code)
	}
	ev.Reply(200, "12345678901")
	if ev.Code != "" {
		t.Errorf("超过 10 位应清空，实际 %q", ev.Code)
	}
}

// Claim 之后 ClaimPossible 必须是 true —— 这是「能不能重试」的核心判据。
func TestEvidenceClaimPossibleFlag(t *testing.T) {
	ev := BeginCheckinEvidence()
	ev.PrepareCredential()
	if ev.ClaimPossible {
		t.Error("准备凭据阶段不该标 claimPossible")
	}
	ev.QueryStatus()
	if ev.ClaimPossible {
		t.Error("查询阶段不该标 claimPossible")
	}
	ev.Claim()
	if !ev.ClaimPossible {
		t.Error("领取阶段必须标 claimPossible")
	}
}

func contains(s, sub string) bool {
	for i := 0; i+len(sub) <= len(s); i++ {
		if s[i:i+len(sub)] == sub {
			return true
		}
	}
	return false
}
