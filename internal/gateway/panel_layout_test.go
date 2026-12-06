package gateway

import (
	"strings"
	"testing"
)

// 面板结构回归：总览 / 任务 两页的分工不能改回去。
//
// 起因（2026-12-06 用户要求）：总览页原来从上到下是
// 客户端连接信息 → 口令 → 运行状态 → WorkBuddy 任务中心 → 全供应商签到
// → 积分明细 → 各供应商额度 → 手动执行 → 思考强度 → 可用模型。
// 结果「同步上游模型目录 / 检测模型可用性」被压在最底下，
// 而签到、自动任务这类按天跑的东西反而在运行状态上面。
//
// 现在的口径：
//   - 总览：接入配置 → 接入模型（同步 + 检测 + 勾选）→ 运行概览
//   - 任务：自动任务开关、签到、额度、积分、手动跑批、思考强度
func TestPanelTabLayout(t *testing.T) {
	s := readPanel(t)

	overview := sectionOf(t, s, `id="page-overview"`)
	tasks := sectionOf(t, s, `id="page-tasks"`)

	// 总览：模型相关必须在运行概览之上
	mustOrder(t, overview, "接入模型", "运行概览")
	mustOrder(t, overview, "接入模型", "运行状态")
	mustContain(t, overview, `id="btnOvSync"`)
	mustContain(t, overview, `id="btnOvProbe"`)
	mustContain(t, overview, `id="models"`)

	// 总览里不该再出现签到 / 任务中心的交互元素
	for _, banned := range []string{`id="btnCkAllRun"`, `id="btnRunTasks"`, `id="ckHoursInput"`,
		`id="allowBox"`, `id="creditBox"`, `id="effortMode"`, `id="checkinBox"`} {
		if strings.Contains(overview, banned) {
			t.Errorf("总览页不应再包含 %s（应放在「任务」页）", banned)
		}
	}

	// 任务页：元素齐全，且顺序是 任务 → 签到 → 额度/积分 → 手动执行
	for _, need := range []string{`id="autoCheckinToggle"`, `id="ckHoursInput"`, `id="btnCkScheduleSave"`,
		`id="checkinBox"`, `id="ckAllBox"`, `id="btnCkAllRun"`, `id="allowBox"`,
		`id="creditBox"`, `id="btnRunTasks"`, `id="btnTaskStatus"`, `id="effortMode"`} {
		mustContain(t, tasks, need)
	}
	mustOrder(t, tasks, "WorkBuddy 任务中心", "全供应商签到")
	mustOrder(t, tasks, "全供应商签到", "各供应商额度")
	mustOrder(t, tasks, "各供应商额度", "WorkBuddy 积分明细")
	mustOrder(t, tasks, "调试与测试", "手动执行")

	// 底部标签栏必须有「任务」，并且顺序在「供应商」前面
	tab := sectionOf(t, s, `<nav class="tabs">`)
	mustContain(t, tab, `data-tab="tasks"`)
	mustOrder(t, tab, `data-tab="tasks"`, `data-tab="providers"`)
	mustOrder(t, tab, `data-tab="overview"`, `data-tab="tasks"`)
}

// 「任务」页的加载器必须挂进 LOADERS，否则切过去是一片空白。
func TestPanelTasksTabHasLoader(t *testing.T) {
	s := readPanel(t)
	block := sectionOf(t, s, "const LOADERS = {")
	for _, fn := range []string{"loadSchedule()", "loadCheckinStatus()", "loadTaskStatus()", "loadCredits()"} {
		mustContain(t, block, fn)
	}
	// 总览不再负责签到与思考强度
	if strings.Contains(block, "await loadEffort()") {
		idx := strings.Index(block, "overview:")
		if idx >= 0 && strings.Contains(block[idx:idx+200], "loadEffort") {
			t.Error("总览加载器不应再加载思考强度")
		}
	}
}

// 自定义中转站：编辑时必须回填，保存时必须显式声明 type=custom-api。
func TestPanelCustomProviderRoundTrip(t *testing.T) {
	s := readPanel(t)
	mustContain(t, s, `id="fPcustomOn"`)
	edit := sectionOf(t, s, "function editProvider(")
	mustContain(t, edit, "fPcustomOn")
	mustContain(t, edit, "fPheaders")
	mustContain(t, edit, "fPauthmode")

	save := sectionOf(t, s, "on('btnProvSave', 'click'")
	mustContain(t, save, "customOn")
	mustContain(t, save, "body.type = 'custom-api'")
	mustContain(t, save, "if (mwAuth) body.authMode = mwAuth")
}

// sectionOf 从 marker 所在位置切到下一个页 / 卡片边界，用来做局部断言。
func sectionOf(t *testing.T, s, marker string) string {
	t.Helper()
	i := strings.Index(s, marker)
	if i < 0 {
		t.Fatalf("找不到标记 %q", marker)
	}
	rest := s[i:]
	for _, end := range []string{"\n</section>", "\n</nav>", "\n}\n", "\n\nconst "} {
		if j := strings.Index(rest, end); j > 0 && j+len(end) < len(rest) {
			rest = rest[:j+len(end)]
		}
	}
	return rest
}

func mustContain(t *testing.T, s, sub string) {
	t.Helper()
	if !strings.Contains(s, sub) {
		t.Errorf("期望包含 %q", sub)
	}
}

func mustOrder(t *testing.T, s, first, second string) {
	t.Helper()
	i := strings.Index(s, first)
	j := strings.Index(s, second)
	if i < 0 || j < 0 {
		t.Fatalf("顺序检查失败：%q=%d %q=%d", first, i, second, j)
	}
	if i > j {
		t.Errorf("顺序不对：%q 应在 %q 之前", first, second)
	}
}
