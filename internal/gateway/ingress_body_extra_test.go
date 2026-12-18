package gateway

import (
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"
)

func TestReadIngressBodyRejectsContentLengthOverflow(t *testing.T) {
	r := httptest.NewRequest(http.MethodPost, "/", strings.NewReader("123456"))
	r.ContentLength = 5
	r.Header.Set("Content-Length", "5")
	got := ReadIngressBody(r, 1024)
	defer got.Close()
	if got.OK() || got.Status != http.StatusRequestEntityTooLarge {
		t.Fatalf("overflow must be rejected, got status=%d class=%s", got.Status, got.Classification)
	}
}
