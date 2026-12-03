package workbuddy

import (
	"encoding/json"
	"strings"
	"testing"
)

// 对话序列必须是 6 帧，且顺序固定
func TestDesktopChatSequence(t *testing.T) {
	seq := desktopChatSequence("conv1", "req1", "msg1", "fast-model", "fast-model")
	if len(seq) != 6 {
		t.Fatalf("应 6 帧，实际 %d", len(seq))
	}
	want := []string{
		"agent_task_created", "chat_message_send", "chat_request_send",
		"chat_message_response", "chat_message_status", "chat_request_response",
	}
	for i, w := range want {
		if seq[i]["eventCode"] != w {
			t.Errorf("第 %d 帧应为 %s，实际 %v", i, w, seq[i]["eventCode"])
		}
	}
	// 关键字段
	if seq[0]["conversationId"] != "conv1" || seq[0]["messageId"] != "msg1" {
		t.Error("首帧的 conv/msg id 不对")
	}
	if seq[2]["traceId"] != "req1" {
		t.Error("chat_request_send 的 traceId 不对")
	}
	// 数值类型必须是数字不是字符串
	if _, ok := seq[3]["inputToken"].(int); !ok {
		t.Errorf("inputToken 应为数字，实际 %T", seq[3]["inputToken"])
	}
	// 嵌套空数组
	if _, ok := seq[2]["mentionContexts"].([]any); !ok {
		t.Error("mentionContexts 应为数组")
	}
}

// Buddy 应用序列 5 帧，且带 position/isFirstPage
func TestDesktopBuddyAppSequence(t *testing.T) {
	seq := desktopBuddyAppSequence("b1", "暗影喵")
	if len(seq) != 5 {
		t.Fatalf("应 5 帧，实际 %d", len(seq))
	}
	if seq[0]["eventCode"] != "buddyapp_discover_click" {
		t.Errorf("首帧不对: %v", seq[0]["eventCode"])
	}
	if seq[4]["eventCode"] != "buddyapp_bindaccount_skip_click" {
		t.Errorf("末帧不对: %v", seq[4]["eventCode"])
	}
	// show 帧要有 position=2
	if seq[1]["position"] != 2 {
		t.Errorf("show 帧 position 应为 2，实际 %v", seq[1]["position"])
	}
	// enter 帧要有 isFirstPage=true
	if seq[2]["isFirstPage"] != true {
		t.Error("enter 帧应带 isFirstPage=true")
	}
}

// 模板序列 = 对话 6 帧 + 2 帧
func TestDesktopTemplateUseSequence(t *testing.T) {
	seq := desktopTemplateUseSequence("c", "r", "tpl1", "模板A")
	if len(seq) != 8 {
		t.Fatalf("应 8 帧，实际 %d", len(seq))
	}
	if seq[6]["eventCode"] != "agent_task_created_with_template" {
		t.Errorf("第 7 帧不对: %v", seq[6]["eventCode"])
	}
	if seq[7]["eventCode"] != "template_used" {
		t.Errorf("第 8 帧不对: %v", seq[7]["eventCode"])
	}
	if seq[7]["template_id"] != "tpl1" {
		t.Error("template_id 不对")
	}
}

// playbook 序列 = 对话 6 帧 + 3 帧
func TestDesktopPlaybookSequence(t *testing.T) {
	seq := desktopPlaybookPromptSequence("c", "r", "case1", "案例A")
	if len(seq) != 9 {
		t.Fatalf("应 9 帧，实际 %d", len(seq))
	}
	if seq[8]["eventCode"] != "playbook_prompt_send" {
		t.Errorf("末帧不对: %v", seq[8]["eventCode"])
	}
}

// 召唤序列 3 帧
func TestDesktopExpertSummonSequence(t *testing.T) {
	e := MarketExpert{
		ExpertID: "ex1", ExpertType: "agent", DisplayNameZh: "专家A",
		ProfessionZh: "职业A", Version: "1.0.0", FirstCategory: "expert-all",
	}
	seq := desktopExpertSummonSequence(e)
	if len(seq) != 3 {
		t.Fatalf("应 3 帧，实际 %d", len(seq))
	}
	if seq[1]["id"] != "ex1" || seq[1]["name"] != "专家A" {
		t.Errorf("召唤帧内容不对: %v", seq[1])
	}
	if seq[2]["eventCode"] != "expert_summoned" {
		t.Errorf("末帧不对: %v", seq[2]["eventCode"])
	}
}

// 专家实际使用：cost 与 type 随 lighthouse 变化
func TestDesktopExpertActualUse(t *testing.T) {
	e := MarketExpert{ExpertID: "ex1", DisplayNameZh: "A", ProfessionZh: "P", Version: "1", FirstCategory: "cat1"}
	normal := desktopExpertActualUse(e, "c", "req-12345678", "craft", false)
	if normal["cost"] != 9000 {
		t.Errorf("普通专家 cost 应 9000，实际 %v", normal["cost"])
	}
	if normal["type"] != "cat1" {
		t.Errorf("type 应为 cat1，实际 %v", normal["type"])
	}
	lh := desktopExpertActualUse(e, "c", "req-12345678", "craft", true)
	if lh["cost"] != 0 {
		t.Errorf("轻量云 cost 应 0，实际 %v", lh["cost"])
	}
	if lh["type"] != "" {
		t.Errorf("轻量云 type 应为空，实际 %v", lh["type"])
	}
	// messageId 取 requestId 后 8 位
	if lh["messageId"] != "msg-12345678" {
		t.Errorf("messageId 不对: %v", lh["messageId"])
	}
}

// 小程序事件：agentName=mp，带 codebuddy 双字段
func TestMiniChatSendEvent(t *testing.T) {
	ev := miniChatSendEvent("conv-mp")
	if ev["agentName"] != "mp" {
		t.Errorf("agentName 应为 mp，实际 %v", ev["agentName"])
	}
	if ev["conversationId"] != "conv-mp" {
		t.Error("conversationId 不对")
	}
	if ev["codebuddy.session_id"] != "conv-mp" {
		t.Error("codebuddy.session_id 不对")
	}
	if _, ok := ev["traceId"].(string); !ok {
		t.Error("traceId 应是字符串")
	}
	// traceId 与 rootRequestId 必须一致
	if ev["traceId"] != ev["rootRequestId"] {
		t.Error("traceId 与 rootRequestId 应一致")
	}
}

// 小程序专家事件
func TestMiniExpertUseEvent(t *testing.T) {
	e := MarketExpert{ExpertID: "ex1", ExpertType: "agent", DisplayNameZh: "专家A"}
	ev := miniExpertUseEvent(e)
	if ev["source"] != "mini_program" {
		t.Errorf("source 应为 mini_program，实际 %v", ev["source"])
	}
	if ev["type"] != "send_message" {
		t.Errorf("type 应为 send_message，实际 %v", ev["type"])
	}
	if ev["expertTitle"] != "专家A" {
		t.Errorf("expertTitle 不对: %v", ev["expertTitle"])
	}
	// 名字为空时退回 profession，再退回 id
	e2 := MarketExpert{ExpertID: "ex2"}
	ev2 := miniExpertUseEvent(e2)
	if ev2["expertTitle"] != "ex2" {
		t.Errorf("应退回 expertId，实际 %v", ev2["expertTitle"])
	}
}

// 定时任务事件
func TestDesktopAutomationCreateEvent(t *testing.T) {
	ev := desktopAutomationCreateEvent("任务A")
	if ev["eventCode"] != "automated_task_create_suc" {
		t.Errorf("eventCode 不对: %v", ev["eventCode"])
	}
	if ev["scheduleType"] != "once" {
		t.Errorf("scheduleType 应为 once，实际 %v", ev["scheduleType"])
	}
	if ev["name"] != "任务A" {
		t.Error("name 不对")
	}
}

// deriveUUID 形态与稳定性
func TestDeriveUUID(t *testing.T) {
	a := deriveUUID("uid1", "salt")
	b := deriveUUID("uid1", "salt")
	if a != b {
		t.Error("同输入应稳定")
	}
	if len(a) != 36 || strings.Count(a, "-") != 4 {
		t.Errorf("应是 UUID 形态，实际 %q", a)
	}
	c := deriveUUID("uid2", "salt")
	if a == c {
		t.Error("不同 uid 应不同")
	}
}

// lastN
func TestLastN(t *testing.T) {
	if got := lastN("abcdefghij", 4); got != "ghij" {
		t.Errorf("lastN=%q", got)
	}
	if got := lastN("ab", 4); got != "ab" {
		t.Errorf("短串应原样返回，实际 %q", got)
	}
}

// 事件序列必须能序列化成合法 JSON（字段值不能是 nil map 之类）
func TestSequencesMarshal(t *testing.T) {
	e := MarketExpert{ExpertID: "ex1", ExpertType: "agent", Version: "1", FirstCategory: "c"}
	all := [][]map[string]any{
		desktopChatSequence("c", "r", "m", "fm", "fm"),
		desktopBuddyAppSequence("b", "n"),
		desktopTemplateUseSequence("c", "r", "t", "tn"),
		desktopPlaybookPromptSequence("c", "r", "cs", "csn"),
		desktopExpertSummonSequence(e),
		{desktopExpertActualUse(e, "c", "req12345678", "craft", false)},
		{miniChatSendEvent("c")},
		{miniExpertUseEvent(e)},
		{desktopAutomationCreateEvent("n")},
	}
	for i, seq := range all {
		if _, err := json.Marshal(seq); err != nil {
			t.Errorf("第 %d 组序列序列化失败: %v", i, err)
		}
	}
}
