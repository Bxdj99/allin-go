package gateway

import (
	"os"
	"strings"
	"testing"
)

func TestPanelDedupesInflightReadOnlyGets(t *testing.T) {
	b, err := os.ReadFile("web/index.html")
	if err != nil {
		t.Fatal(err)
	}
	s := string(b)
	for _, want := range []string{
		"const _apiGetInflight = new Map()",
		"const dedupeKey = path + '|' + (S.key || '')",
		"method === 'GET' && !opts.noDedupe && _apiGetInflight.has(dedupeKey)",
		"if (S.tab === name) return;",
		"await Promise.all([loadLogs(), loadDiag(), loadQuality(), loadToolUsage()])",
		"<th>缓存命中*",
		"r.cacheKnown",
	} {
		if !strings.Contains(s, want) {
			t.Errorf("panel optimization marker missing: %s", want)
		}
	}
	if strings.Contains(s, "// 这两份统计不受日志开关影响，单独拉\n  loadQuality();\n  loadToolUsage();") {
		t.Fatal("loadLogs still performs duplicate quality/tools requests")
	}
}
