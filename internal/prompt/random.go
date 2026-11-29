package prompt

import "crypto/rand"

// randomRead 填充随机字节。
func randomRead(b []byte) (int, error) { return rand.Read(b) }
