package doubaowork

import (
	"encoding/json"
	"strings"
)

// 上游请求体构造。
//
// 结构照抄上游 DoubaoWorkProtocol.upstreamBody：一条 user 消息塞两个 block
// （附件块 + 文本块），外面套 client_meta 与 option。
// 我们暂不支持附件（图片上传是独立的四步 S3 签名流程），所以只发文本块。

// BuildUpstreamBody 构造 /chat/completion 的请求体。
//
// botID 为空时用 FallbackBot；modelKey 是上游的模型标识（目录里的 key）。
func BuildUpstreamBody(botID string, p *Prepared, modelKey string, effortLevel int) ([]byte, error) {
	bot := strings.TrimSpace(botID)
	if bot == "" {
		bot = FallbackBot
	}

	// 文本块
	textBlock := map[string]any{
		"block_type": 10000,
		"block_id":   newUUID(),
		"parent_id":  "",
		"content": map[string]any{
			"text_block": map[string]any{
				"text":          p.Prompt,
				"icon_url":      "",
				"icon_url_dark": "",
				"summary":       "",
			},
			"pc_event_block": "",
		},
		"meta_info":     []any{},
		"extra_info":    map[string]any{},
		"append_fields": []any{},
	}

	level := effortLevel
	if level == 0 {
		level = 8 // auto
	}

	option := map[string]any{
		"need_create_conversation": true,
		"send_message_scene":       "",
		"create_time_ms":           0, // 下面填
		"unique_key":               newUUID(),
		"agent_mode":               0,
		"need_deep_think":          nil,
		"conversation_mode":        2,
		"conversation_init_option": map[string]any{"need_ack_conversation": true},
		"conversation_init_ext": map[string]any{
			"model_item_key":   modelKey,
			"mode_id":          "",
			"reasoning_effort": itoa(level),
		},
		"model_config": map[string]any{
			"model_item_key":     modelKey,
			"model_extra_params": map[string]any{},
			"reasoning_effort":   level,
		},
		"aggregate_params": map[string]any{
			"conversation_mode": "2",
			"mode_id":           "",
			"model_item_key":    modelKey,
			"agent_mode":        "0",
			"reasoning_effort":  itoa(level),
			"provider_id":       "",
		},
		"sse_recv_event_options":    map[string]any{"support_chunk_delta": true},
		"support_lazy_fetch_stream": false,
		"recovery_option": map[string]any{
			"is_recovery":            false,
			"req_create_time_sec":    0,
			"append_sse_event_scene": 0,
		},
		"message_from":                0,
		"scene_type":                  0,
		"collect_id":                  "",
		"is_audio":                    false,
		"answer_with_suggest":         false,
		"tts_switch":                  false,
		"click_clear_context":         false,
		"from_suggest":                false,
		"is_regen":                    false,
		"is_replace":                  false,
		"disable_sse_cache":           false,
		"select_text_action":          "",
		"start_seq":                   0,
		"regen_query_id":              []any{},
		"edit_query_id":               []any{},
		"regen_instruction":           "",
		"is_ai_playground":            false,
		"is_old_user":                 false,
		"message_storage_type":        0,
		"related_deleted_message_ids": map[string]any{},
		"connector_info_list":         []any{},
	}

	nowMs := nowMillis()
	option["create_time_ms"] = nowMs
	if ro, ok := option["recovery_option"].(map[string]any); ok {
		ro["req_create_time_sec"] = nowMs / 1000
	}

	body := map[string]any{
		"client_meta": map[string]any{
			"bot_id":                bot,
			"conversation_id":       "",
			"local_conversation_id": "local_" + strings.ReplaceAll(newUUID(), "-", ""),
			"last_section_id":       "",
			"last_message_index":    0,
			"local_permissions":     []any{},
		},
		"messages": []any{
			map[string]any{
				"local_message_id":      newUUID(),
				"local_conversation_id": "",
				"section_id":            "",
				"message_id":            "",
				"parent_id":             "",
				"role":                  "user",
				"content":               []any{textBlock},
				"content_type":          1,
				"message_status":        1,
				"meta_info":             []any{},
				"extra_info":            map[string]any{},
			},
		},
		"option": option,
	}
	return json.Marshal(body)
}
