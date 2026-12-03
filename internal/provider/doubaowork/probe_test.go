package doubaowork

import (
	"bytes"
	"context"
	"fmt"
	"io"
	"net/http"
	"os"
	"testing"
)

func TestProbeRaw(t *testing.T) {
	ck := os.Getenv("DB_COOKIE")
	if ck == "" {
		t.Skip("need DB_COOKIE")
	}
	acct := &Account{Cookie: ck}
	p, _ := Prepare([]byte(`{"model":"Aoe","messages":[{"role":"user","content":"ok"}]}`), "Aoe")
	body, _ := BuildUpstreamBody(acct.BotID, p, "Aoe", 8)

	u := buildURL(acct, ChatPath, nil)
	fmt.Printf("URL: %s\n", u)
	req, _ := http.NewRequestWithContext(context.Background(), "POST", u, bytes.NewReader(body))
	for k, vs := range standardHeaders(acct, "text/event-stream") {
		for _, v := range vs {
			req.Header.Set(k, v)
		}
	}
	req.Header.Set("Content-Type", "application/json")
	resp, err := HTTPClient.Do(req)
	if err != nil {
		t.Fatalf("%v", err)
	}
	defer resp.Body.Close()
	fmt.Printf("Status: %d\n", resp.StatusCode)
	for k, v := range resp.Header {
		fmt.Printf("  %s: %v\n", k, v)
	}
	raw, _ := io.ReadAll(io.LimitReader(resp.Body, 300))
	fmt.Printf("Body前300: %s\n", string(raw))
}
