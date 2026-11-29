package zcode

import (
	"context"
	"encoding/json"
	"fmt"
	"os"
	"testing"
	"time"
)

// 直接打上游 poll 接口，看原始返回长什么样。
func TestRawPollShape(t *testing.T) {
	raw, err := os.ReadFile("/tmp/zflow.json")
	if err != nil {
		t.Skip("没有 flow 数据")
	}
	var f struct {
		FlowID   string `json:"flowId"`
		PollAuth string `json:"pollAuth"`
		Device   string `json:"device"`
	}
	if err := json.Unmarshal(raw, &f); err != nil {
		t.Fatal(err)
	}
	ctx, cancel := context.WithTimeout(context.Background(), 20*time.Second)
	defer cancel()
	env, err := doCall(ctx, "GET", ZCode+pathOAuthPoll+f.FlowID, f.PollAuth, nil, f.Device, nil)
	if err != nil {
		t.Fatalf("poll 失败: %v", err)
	}
	b, _ := json.MarshalIndent(env, "", "  ")
	fmt.Printf("原始返回:\n%s\n", string(b))
}
