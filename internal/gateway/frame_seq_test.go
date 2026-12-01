package gateway

import (
	"os"
	"testing"
)

// 模拟真实 SSE 流喂给 inspector，验证 usage 能被抽到。
func TestInspectorFullStream(t *testing.T) {
	raw, err := os.ReadFile("testdata/workbuddy_stream_frame.json")
	if err != nil {
		t.Skip("无样本")
	}
	insp := &sseInspector{}
	// 模拟：心跳 + 内容帧 + usage 帧 + [DONE]
	insp.feed([]byte(": heartbeat\n\n"))
	insp.feed([]byte("data: {\"choices\":[{\"delta\":{\"content\":\"OK\"}}],\"usage\":null}\n\n"))
	insp.feed([]byte("data: " + string(raw) + "\n\n"))
	insp.feed([]byte("data: [DONE]\n\n"))

	u := insp.result()
	t.Logf("In=%d Out=%d Total=%d CacheRead=%d(has=%v)", u.In, u.Out, u.Total, u.CacheRead, u.hasCacheRead)
	if u.In == 0 {
		t.Fatal("整条流喂完后仍然解析不到 token —— 说明帧切分或结算有问题")
	}
}
