package qoder

import (
	"strings"
	"testing"
)

// 没有 [DONE]、也没有 finish_reason 的流必须判为截断（N12）。
func TestRelayStreamRejectsTruncated(t *testing.T) {
	truncated := "data: {\"choices\":[{\"index\":0,\"delta\":{\"content\":\"半\"},\"finish_reason\":null}]}\n\n"
	var out strings.Builder
	if err := RelayStream(&out, strings.NewReader(truncated)); err == nil {
		t.Fatal("缺少终止帧的流不应返回成功")
	}

	complete := truncated +
		"data: {\"choices\":[{\"index\":0,\"delta\":{},\"finish_reason\":\"stop\"}]}\n\n" +
		"data: [DONE]\n\n"
	out.Reset()
	if err := RelayStream(&out, strings.NewReader(complete)); err != nil {
		t.Fatalf("正常流应通过: %v", err)
	}
	if !strings.Contains(out.String(), "[DONE]") {
		t.Fatalf("输出应包含 [DONE]：%s", out.String())
	}
}

func TestAggregateRejectsTruncated(t *testing.T) {
	truncated := "data: {\"choices\":[{\"index\":0,\"delta\":{\"content\":\"半\"},\"finish_reason\":null}]}\n\n"
	if _, err := Aggregate(strings.NewReader(truncated), "m"); err == nil {
		t.Fatal("聚合器不应把截断包装成正常完成")
	}
}
