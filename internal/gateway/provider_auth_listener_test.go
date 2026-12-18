package gateway

import (
	"errors"
	"net"
	"strings"
	"testing"
)

type fakeCallbackListener struct{ closed bool }

func (l *fakeCallbackListener) Accept() (net.Conn, error) { return nil, errors.New("closed") }
func (l *fakeCallbackListener) Close() error              { l.closed = true; return nil }
func (l *fakeCallbackListener) Addr() net.Addr {
	return &net.TCPAddr{IP: net.IPv4(127, 0, 0, 1), Port: 12345}
}

func TestStartCodeWaiterClosesIPv4WhenIPv6BindFails(t *testing.T) {
	original := listenCodeCallback
	t.Cleanup(func() { listenCodeCallback = original })

	v4, v6 := &fakeCallbackListener{}, errors.New("simulated IPv6 unavailable")
	calls := 0
	listenCodeCallback = func(network, address string) (net.Listener, error) {
		calls++
		switch calls {
		case 1:
			if network != "tcp" || !strings.HasPrefix(address, "127.0.0.1:") {
				t.Fatalf("unexpected IPv4 bind: %s %s", network, address)
			}
			return v4, nil
		case 2:
			if network != "tcp" || !strings.HasPrefix(address, "[::1]:") {
				t.Fatalf("unexpected IPv6 bind: %s %s", network, address)
			}
			return nil, v6
		default:
			t.Fatalf("unexpected listener call %d", calls)
			return nil, v6
		}
	}

	cw, err := startCodeWaiter(12345, "/callback")
	if err == nil || !strings.Contains(err.Error(), "IPv6 回环回调监听失败") {
		t.Fatalf("expected contextual IPv6 bind error, got waiter=%v err=%v", cw, err)
	}
	if cw != nil {
		t.Fatalf("failed dual-stack startup returned waiter: %#v", cw)
	}
	if calls != 2 {
		t.Fatalf("expected both binds attempted, got %d", calls)
	}
	if !v4.closed {
		t.Fatal("IPv4 listener must be closed on partial startup failure")
	}
}
