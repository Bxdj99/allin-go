package workbuddy

import (
	"context"
	"errors"
	"io"
	"net/http"
	"strings"
	"testing"
)

type refreshFailReader struct{}

func (refreshFailReader) Read(p []byte) (int, error) {
	payload := `{"data":{"accessToken":"a.b.c"}}`
	if len(p) < len(payload) {
		return 0, errors.New("read buffer unexpectedly small")
	}
	copy(p, payload)
	return len(payload), errors.New("truncated response")
}
func (refreshFailReader) Close() error { return nil }

func TestRefreshAccountRejectsResponseReadError(t *testing.T) {
	old := HTTPClient
	HTTPClient = &http.Client{Transport: roundTripFunc(func(*http.Request) (*http.Response, error) {
		return &http.Response{StatusCode: http.StatusOK, Body: refreshFailReader{}, Header: make(http.Header)}, nil
	})}
	t.Cleanup(func() { HTTPClient = old })

	_, err := RefreshAccount(context.Background(), "workbuddy", "", "refresh", "")
	if err == nil || !strings.Contains(err.Error(), "读取续期响应失败") {
		t.Fatalf("expected response read error, got %v", err)
	}
}

type roundTripFunc func(*http.Request) (*http.Response, error)

func (f roundTripFunc) RoundTrip(r *http.Request) (*http.Response, error) { return f(r) }

var _ io.ReadCloser = refreshFailReader{}
