package doubaowork

import "time"

// mustTime 解析 RFC3339 时间，失败直接 panic（测试辅助）。
func mustTime(s string) time.Time {
	t, err := time.Parse(time.RFC3339, s)
	if err != nil {
		panic(err)
	}
	return t
}
