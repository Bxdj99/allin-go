package prompt

import (
	"encoding/json"
)

// ParsePrivacyConfig 解析网关配置里存的隐私脱敏配置。
//
// 与 ParseMiddleware 同款约定：raw 为空或格式不对时返回默认配置，
// 绝不返回 nil 让调用方去判空 —— 脱敏是安全默认开的，不能因为
// 配置写坏就退化成「什么都不脱敏」。
func ParsePrivacyConfig(raw []byte) *PrivacyConfig {
	def := DefaultPrivacyConfig()
	if len(raw) == 0 {
		return def
	}
	var cfg PrivacyConfig
	if err := json.Unmarshal(raw, &cfg); err != nil {
		return def
	}
	// 未出现的开关沿用默认值（客户端只传想改的那几项时不会被清零）。
	var probe map[string]json.RawMessage
	if err := json.Unmarshal(raw, &probe); err == nil {
		if _, ok := probe["enabled"]; !ok {
			cfg.Enabled = def.Enabled
		}
		if _, ok := probe["maskApiKeys"]; !ok {
			cfg.MaskAPIKeys = def.MaskAPIKeys
		}
		if _, ok := probe["maskEmails"]; !ok {
			cfg.MaskEmails = def.MaskEmails
		}
		if _, ok := probe["maskPhones"]; !ok {
			cfg.MaskPhones = def.MaskPhones
		}
	}
	return &cfg
}

// MaskTextOnce 脱敏一段文本，用一次性会话（不保留还原映射）。
//
// 用于「只为安全展示」的场景：诊断落盘、日志、面板回显。
// 如果调用方之后需要把占位符还原成原值，就自己 NewPrivacySession()
// 保留会话，而不是用这个。
func MaskTextOnce(input string, cfg *PrivacyConfig) (string, int) {
	sess := NewPrivacySession()
	out, err := sess.MaskPrivacy(input, cfg)
	if err != nil {
		return input, 0
	}
	return out, sess.InterceptedCount()
}

// ValidatePrivacyPattern 校验一条自定义脱敏正则。
//
// 为什么要单独导出：面板保存前要能给出「这条写错了」的明确提示，
// 而不是存进配置后静默跳过（原本 compileCustomPattern 出错就是 continue，
// 用户以为生效了其实没跑）。
func ValidatePrivacyPattern(raw string) error {
	_, err := compileCustomPattern(raw)
	return err
}
