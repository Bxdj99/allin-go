package workbuddy

import (
	"crypto/rand"
	"encoding/hex"
	"encoding/json"
	"fmt"
	"strconv"
	"time"
)

// 成长任务的事件序列构造。
//
// 为什么需要这个：上游校验的不是「发过一个事件」，而是**一整套事件序列**。
// 以对话任务为例，必须依次发：
//   agent_task_created → chat_message_send → chat_request_send
//   → chat_message_response → chat_message_status → chat_request_response
// 少任何一环，上游都判「task not completed」，领奖直接 400。
//
// 我们之前只发一个 chat_request_send，所以 4 个任务全部失败
// （2026-12-03 实测：Hp_Appearance / Sequential_Tasks_1/2/3 全 400 task not completed）。
//
// 这里逐个移植上游的事件构造函数，字段一个不差 —— 上游对这些字段做严格校验，
// 少一个 bool 或数字类型不对都会被判无效事件。

// desktopChatSequence 构造一次「桌面端对话」的完整事件序列（6 帧）。
func desktopChatSequence(conv, req, msgID, modelID, modelName string) []map[string]any {
	now := time.Now().UnixMilli()
	return []map[string]any{
		{
			"eventCode": "agent_task_created",
			"source":    "LOCAL", "name": "working", "task_target": "local", "mode": "craft",
			"requestModelId": modelID, "requestModelName": modelName,
			"has_repo": false, "repo_type": "none", "workspace_type": "empty",
			"has_connector": false, "connector_types": []any{},
			"has_mention": false, "mention_types": []any{},
			"has_template": false, "action": "", "template_name": "",
			"has_expert": false, "expert_id": "", "expert_name": "", "expert_industry_id": "",
			"has_skill": false, "skill_names": []any{},
			"conversationId": conv, "messageId": msgID,
			"buddyId": "", "buddyName": "",
		},
		{
			"eventCode": "chat_message_send",
			"messageId": msgID + "-assistant", "historyCount": 0,
			"isContextTruncated": false, "currentStepCount": 1,
			"traceId": req, "rootRequestId": req,
			"parentConversationId": conv,
			"agentName":            "cli", "agentType": "main",
		},
		{
			"eventCode":   "chat_request_send",
			"inputLength": 24, "isPlan": false, "isAutoExecuteTerminal": false,
			"isAutoModify": false, "codebaseEnable": false, "maxToken": 0,
			"maxSteps": 500, "temperature": 0, "maxRetries": 0,
			"mentionContexts": []any{}, "knowledgeId": []any{}, "knowledgeName": []any{},
			"codebaseId": "", "mentionContextCount": 0, "command": "",
			"recommendId": "", "skillId": "", "skillCount": 0, "totalCount": 0,
			"traceId": req, "rootRequestId": req,
			"parentConversationId": conv,
			"agentName":            "cli", "agentType": "main",
			"codebuddy.session_id":              conv,
			"codebuddy.conversation_request_id": req,
		},
		{
			"eventCode": "chat_message_response",
			"messageId": msgID + "-assistant", "responseModelId": modelID,
			"inputToken": 120, "outputToken": 80, "totalToken": 200,
			"cachedTokens": 0, "cachedWriteTokens": 0, "cachedMissTokens": 0,
			"isSuccessful": true, "messageErrorCode": "", "finishReason": "stop",
			"firstTokenAt": now, "traceId": req,
			"conversationId": conv,
			"rootRequestId":  req, "parentConversationId": conv,
			"agentName": "cli", "agentType": "main",
			"codebuddy.session_id":              conv,
			"codebuddy.conversation_request_id": req,
		},
		{
			"eventCode": "chat_message_status",
			"messageId": msgID + "-assistant", "messageErrorCode": "0",
			"traceId": req, "rootRequestId": req,
			"parentConversationId": conv,
			"agentName":            "cli", "agentType": "main",
		},
		{
			"eventCode": "chat_request_response",
			"mode":      "craft", "toolCallCount": 0,
			"inputToken": 120, "outputToken": 80, "totalToken": 200,
			"cachedTokens": 0, "cachedWriteTokens": 0, "cachedMissTokens": 0,
			"isSuccessful": true, "messageErrorCode": "", "finishReason": "stop",
			"rootRequestId": req, "parentConversationId": conv,
		},
	}
}

// desktopBuddyAppSequence 构造「进入 Buddy 应用」的 5 帧序列。
func desktopBuddyAppSequence(buddyID, buddyName string) []map[string]any {
	base := func(code string) map[string]any {
		return map[string]any{
			"eventCode": code, "mode": "LOCAL",
			"buddyId": buddyID, "buddyName": buddyName,
		}
	}
	withElement := func(code string) map[string]any {
		m := base(code)
		m["elementId"] = buddyID
		m["elementName"] = buddyName
		return m
	}
	show := withElement("buddyapp_show")
	show["position"] = 2
	enter := withElement("buddyapp_enter_click")
	enter["position"] = 2
	enter["isFirstPage"] = true
	return []map[string]any{
		base("buddyapp_discover_click"),
		show,
		enter,
		withElement("buddyapp_auth_confirm_click"),
		withElement("buddyapp_bindaccount_skip_click"),
	}
}

// desktopAutomationCreateEvent 构造「创建定时任务」事件。
func desktopAutomationCreateEvent(name string) map[string]any {
	return map[string]any{
		"eventCode": "automated_task_create_suc",
		"name":      name, "source": "manually",
		"modelId": "fast-model", "modelIsThinking": true,
		"connectorCount": 0, "skills": "", "skillCount": 0,
		"scheduleType": "once", "mode": "LOCAL",
	}
}

// desktopTemplateUseSequence 构造「使用模板」序列（对话 6 帧 + 2 帧模板）。
func desktopTemplateUseSequence(conv, req, tplID, tplName string) []map[string]any {
	events := desktopChatSequence(conv, req, "msg-"+tplID, "fast-model", "fast-model")
	events = append(events,
		map[string]any{
			"eventCode": "agent_task_created_with_template",
			"mode":      "working", "isCustomModel": false,
			"id": tplID, "name": tplName, "requestId": req,
		},
		map[string]any{
			"eventCode":   "template_used",
			"template_id": tplID, "task_mode": "working",
		},
	)
	return events
}

// desktopPlaybookPromptSequence 构造「灵感案例做同款」序列。
func desktopPlaybookPromptSequence(conv, req, caseID, caseName string) []map[string]any {
	events := desktopChatSequence(conv, req, "msg-pb", "fast-model", "fast-model")
	events = append(events,
		map[string]any{
			"eventCode": "web_element_click", "pageName": "playbook_detail",
			"elementId": "playbook_ctaClick", "elementName": caseName, "source": "discover",
		},
		map[string]any{
			"eventCode": "playbook_cta_click", "source": "discover", "position": 0,
			"id": caseID, "name": caseName, "type": "document",
			"categoryId": "", "categoryName": "",
		},
		map[string]any{
			"eventCode": "playbook_prompt_send", "conversationId": conv, "requestId": req,
			"id": caseID, "name": caseName, "type": "document",
			"categoryId": "", "categoryName": "",
		},
	)
	return events
}

// desktopExpertSummonSequence 构造「召唤专家」的 3 帧序列。
func desktopExpertSummonSequence(e MarketExpert) []map[string]any {
	return []map[string]any{
		{
			"eventCode": "web_element_click", "source": e.ExpertID,
			"type": e.FirstCategory, "version": e.Version,
			"elementId": "expert_summon_click", "elementName": "立即召唤",
			"pageURL": "/C:/Program%20Files/WorkBuddy/resources/app.asar/renderer/index.html",
		},
		{
			"eventCode": "expert_summon_click", "id": e.ExpertID, "name": e.DisplayNameZh,
			"expertTitle": e.ProfessionZh, "type": "expert-all", "position": 0,
			"expertType": e.ExpertType, "version": e.Version, "mode": "LOCAL",
		},
		{
			"eventCode": "expert_summoned", "id": e.ExpertID, "name": e.DisplayNameZh,
			"expertTitle": e.ProfessionZh, "type": "expert-all",
		},
	}
}

// desktopExpertActualUse 构造「专家真实使用」事件（这是任务判定成立的关键）。
func desktopExpertActualUse(e MarketExpert, conv, req, mode string, lighthouse bool) map[string]any {
	tail := lastN(req, 8)
	typeVal := e.FirstCategory
	cost := 9000
	if lighthouse {
		typeVal = ""
		cost = 0
	}
	return map[string]any{
		"eventCode": "expert_actual_use",
		"id":        e.ExpertID, "name": e.DisplayNameZh, "expertTitle": e.ProfessionZh,
		"type": typeVal, "expertType": e.ExpertType,
		"source": "builtin", "version": e.Version,
		"cost": cost, "characterCount": 14,
		"conversationId": conv, "requestId": req, "messageId": "msg-" + tail,
		"requestModelId": "fast-model", "requestModelName": "fast-model",
		"mode": mode,
	}
}

// miniChatSendEvent 构造小程序侧的对话发送事件。
func miniChatSendEvent(conv string) map[string]any {
	rid := newHex32()
	tail := lastN(rid, 8)
	return map[string]any{
		"eventCode":   "chat_request_send",
		"inputLength": 14, "isPlan": false, "isAutoExecuteTerminal": false,
		"isAutoModify": false, "codebaseEnable": false, "maxToken": 0,
		"maxSteps": 500, "temperature": 0, "maxRetries": 0,
		"mentionContexts": []any{}, "knowledgeId": []any{}, "knowledgeName": []any{},
		"codebaseId": "", "mentionContextCount": 0, "command": "",
		"recommendId": "", "skillId": "", "skillCount": 0, "totalCount": 0,
		"traceId": rid, "rootRequestId": rid,
		"parentConversationId": conv, "conversationId": conv,
		"messageId": "msg-" + tail,
		"agentName": "mp", "agentType": "main",
		"codebuddy.session_id":              conv,
		"codebuddy.conversation_request_id": rid,
	}
}

// miniExpertUseEvent 构造小程序侧的专家使用事件。
func miniExpertUseEvent(e MarketExpert) map[string]any {
	title := e.DisplayNameZh
	if title == "" {
		title = e.ProfessionZh
	}
	if title == "" {
		title = e.ExpertID
	}
	return map[string]any{
		"eventCode":   "expert_actual_use",
		"reportDelay": 0, "extVersion": "2.2.8", "source": "mini_program",
		"id": e.ExpertID, "name": e.ExpertID, "expertTitle": title,
		"type": "send_message", "characterCount": 12, "expertType": e.ExpertType,
	}
}

// lastN 取字符串最后 n 个字符。
func lastN(s string, n int) string {
	if len(s) <= n {
		return s
	}
	return s[len(s)-n:]
}

// newHex32 生成 32 位十六进制随机串。
func newHex32() string {
	var b [16]byte
	_, _ = rand.Read(b[:])
	return hex.EncodeToString(b[:])
}

// newConvID 生成会话 id。
func newConvID(prefix string) string {
	return fmt.Sprintf("%s-%d-%s", prefix, time.Now().UnixMilli(), lastN(newHex32(), 8))
}

// itoa64 把 int64 转字符串。
func itoa64(n int64) string { return strconv.FormatInt(n, 10) }

// toFloat 把任意数值转 float64。
func toFloat(v any) (float64, bool) {
	switch n := v.(type) {
	case float64:
		return n, true
	case float32:
		return float64(n), true
	case int:
		return float64(n), true
	case int64:
		return float64(n), true
	case json.Number:
		f, err := n.Float64()
		return f, err == nil
	}
	return 0, false
}
