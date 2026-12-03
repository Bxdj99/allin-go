package catpaw

import (
	"bytes"
	"strings"

	"allin/internal/provider/oai"
)

// testWriter 是最小的 io.Writer 实现，避免测试里引 bytes.Buffer 的别名冲突。
type testWriter struct {
	buf bytes.Buffer
}

func (w *testWriter) Write(p []byte) (int, error) { return w.buf.Write(p) }
func (w *testWriter) String() string              { return w.buf.String() }

func newTestStream(w *testWriter, model string) *oai.Stream { return oai.NewStream(w, model) }

// trimSSE 取出第一帧 data: 后面的 JSON。
func trimSSE(s string) string {
	s = strings.TrimSpace(s)
	if i := strings.Index(s, "data: "); i >= 0 {
		s = s[i+len("data: "):]
	}
	if i := strings.Index(s, "\n\n"); i >= 0 {
		s = s[:i]
	}
	return s
}
