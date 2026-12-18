package doubaowork

import (
	"bytes"
	"strings"
	"testing"
)

func TestStreamSkipsManyHeartbeatFramesWithoutRecursion(t *testing.T) {
	var b strings.Builder
	for i := 0; i < 10000; i++ {
		b.WriteString(": heartbeat\n\n")
	}
	b.WriteString(ev("STREAM_CHUNK", `{"message_id":"m1","patch_op":[{"patch_object":1,"patch_type":2,"patch_value":{"content_block":[{"block_type":10000,"block_id":"b1","content":{"text_block":{"text":"ok"}}}]}}]}`))
	b.WriteString(ev("SSE_REPLY_END", `{"end_type":3}`))

	var out bytes.Buffer
	s := NewStream(strings.NewReader(b.String()), &Prepared{}, "m", &out)
	if err := s.Run(); err != nil {
		t.Fatalf("heartbeat frames must be skipped: %v", err)
	}
	if got := s.FullText(); got != "ok" {
		t.Fatalf("text=%q, want ok", got)
	}
}
