package doubaowork

import (
	"context"
	"fmt"
	"os"
	"testing"
)

func TestProbeModels(t *testing.T) {
	ck := os.Getenv("DB_COOKIE")
	if ck == "" { t.Skip("need DB_COOKIE") }
	ms, err := FetchModels(context.Background(), &Account{Cookie: ck})
	fmt.Printf("err=%v 共 %d 个\n", err, len(ms))
	for i, m := range ms {
		if i >= 8 { break }
		fmt.Println("  ", m)
	}
}
