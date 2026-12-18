package gateway

import (
	"net/http"
	"net/http/httptest"
	"testing"
)

func TestNilServerAuthReturns503InsteadOfPanic(t *testing.T) {
	var s *Server
	w := httptest.NewRecorder()
	h := s.withAuth(func(http.ResponseWriter, *http.Request) {})
	h(w, httptest.NewRequest(http.MethodGet, "/", nil))
	if w.Code != http.StatusServiceUnavailable {
		t.Fatalf("status=%d want %d", w.Code, http.StatusServiceUnavailable)
	}
}
