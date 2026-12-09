package provider

import (
	"net/http"
	"testing"

	"allin/internal/provider/workbuddy"
)

func TestGatewayHTTPClientDisablesHTTP2(t *testing.T) {
	tr, ok := HTTPClient.Transport.(*http.Transport)
	if !ok {
		t.Fatalf("HTTPClient.Transport = %T, 需要 *http.Transport", HTTPClient.Transport)
	}
	if tr.ForceAttemptHTTP2 {
		t.Fatal("HTTPClient 不能协商 HTTP/2：WorkBuddy /v2/chat/completions 在 h2 下会卡住")
	}
}

func TestWorkBuddyHTTPClientDisablesHTTP2(t *testing.T) {
	tr, ok := workbuddy.HTTPClient.Transport.(*http.Transport)
	if !ok {
		t.Fatalf("workbuddy.HTTPClient.Transport = %T, 需要 *http.Transport", workbuddy.HTTPClient.Transport)
	}
	if tr.ForceAttemptHTTP2 {
		t.Fatal("workbuddy.HTTPClient 不能协商 HTTP/2：/v2/chat/completions 在 h2 下会卡住")
	}
}
