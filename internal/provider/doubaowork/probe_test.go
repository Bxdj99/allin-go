package doubaowork

import (
	"context"
	"encoding/json"
	"fmt"
	"os"
	"testing"
)

func TestProbeLaunchIDs(t *testing.T) {
	ck := os.Getenv("DB_COOKIE")
	if ck == "" {
		t.Skip("need DB_COOKIE")
	}
	acct := &Account{Cookie: ck}
	raw, err := apiJSON(context.Background(), acct, "/alice/user/launch", []byte("{}"))
	if err != nil {
		t.Fatalf("%v", err)
	}
	var m map[string]any
	json.Unmarshal(raw, &m)
	// 打印所有 key，找设备相关
	for k, v := range m {
		ks := fmt.Sprintf("%v", v)
		if len(ks) > 60 {
			ks = ks[:60]
		}
		if len(k) < 40 {
			fmt.Printf("%-40s = %s\n", k, ks)
		}
	}
}
