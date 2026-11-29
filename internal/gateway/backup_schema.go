package gateway

import (
	"encoding/json"
	"errors"
	"fmt"
)

// 备份配置的结构校验。
//
// 移植自上游 BackupConfigSchema.java。
//
// 用途：导入备份时先验结构，别让一份坏配置把网关搞成起不来。
//
// 设计原则（照抄上游）：
//   - **只校验消费的字段**，其它遗留字段原样保留 ——
//     旧版本导出的配置里有我们不认识的字段，不能因为不认识就拒绝；
//   - 校验失败统一报同一个错误，不回显细节 ——
//     细节可能含凭据片段。

// ErrInvalidBackupConfig 表示备份配置结构不合法。
var ErrInvalidBackupConfig = errors.New("备份配置不合法")

// allowedProtocols 是已知的协议族。
var allowedProtocols = map[string]bool{
	"openai": true, "anthropic": true, "responses": true, "gemini": true,
	"antigravity": true, "qoder": true, "codex": true, "copilot": true,
	"minimax": true, "deepseek-web": true, "cline": true, "catpaw": true,
	"trae": true,
}

// ValidateBackupConfig 校验一份备份配置。
//
// 输入是原始 JSON 字节。
func ValidateBackupConfig(raw []byte) error {
	var root map[string]any
	if err := json.Unmarshal(raw, &root); err != nil {
		return ErrInvalidBackupConfig
	}

	// server 必须存在且是对象
	server, err := schemaObject(root, "server", true)
	if err != nil {
		return err
	}
	if _, has := server["authKey"]; has {
		if _, ok := server["authKey"].(string); !ok {
			return ErrInvalidBackupConfig
		}
	}
	if _, has := server["host"]; has {
		if _, ok := server["host"].(string); !ok {
			return ErrInvalidBackupConfig
		}
	}
	if v, has := server["port"]; has {
		if err := schemaInteger(v, 1, 65535); err != nil {
			return err
		}
	}

	// providers 必须存在且是数组
	providers, err := schemaArray(root, "providers", true)
	if err != nil {
		return err
	}
	seenIDs := map[string]bool{}
	for _, pit := range providers {
		p, ok := pit.(map[string]any)
		if !ok {
			return ErrInvalidBackupConfig
		}
		id, ok := p["id"].(string)
		if !ok || trimSpace(id) == "" || seenIDs[id] {
			return ErrInvalidBackupConfig
		}
		seenIDs[id] = true

		if proto, has := p["protocol"]; has {
			s, ok := proto.(string)
			if !ok || !allowedProtocols[s] {
				return ErrInvalidBackupConfig
			}
		}

		// models 只能是字符串数组
		if models, err := schemaArray(p, "models", false); err != nil {
			return err
		} else if models != nil {
			for _, m := range models {
				if _, ok := m.(string); !ok {
					return ErrInvalidBackupConfig
				}
			}
		}

		// accounts 只能是对象数组
		accounts, err := schemaArray(p, "accounts", false)
		if err != nil {
			return err
		}
		if accounts != nil {
			for _, a := range accounts {
				if _, ok := a.(map[string]any); !ok {
					return ErrInvalidBackupConfig
				}
			}
		}

		// trae-cn 的账号必须有唯一 id 和 generation
		if id == "trae-cn" && p["protocol"] == "trae" && accounts != nil {
			accountIDs := map[string]bool{}
			for _, ait := range accounts {
				a, _ := ait.(map[string]any)
				aid, _ := a["id"].(string)
				gen, _ := a["generation"].(string)
				if aid == "" || accountIDs[aid] || gen == "" {
					return ErrInvalidBackupConfig
				}
				accountIDs[aid] = true
			}
		}

		// keys 是字符串或 {key, off, enabled} 对象
		keys, err := schemaArray(p, "keys", false)
		if err != nil {
			return err
		}
		for _, kit := range keys {
			switch k := kit.(type) {
			case string:
				if len(k) > 16384 {
					return ErrInvalidBackupConfig
				}
			case map[string]any:
				v, ok := k["key"].(string)
				if !ok || len(v) > 16384 {
					return ErrInvalidBackupConfig
				}
				for _, name := range []string{"off", "enabled"} {
					if raw, has := k[name]; has {
						if _, ok := raw.(bool); !ok {
							return ErrInvalidBackupConfig
						}
					}
				}
			default:
				return ErrInvalidBackupConfig
			}
		}
	}

	// affinity 只允许 enabled 一个字段
	if affinity, err := schemaObject(root, "affinity", false); err != nil {
		return err
	} else if affinity != nil {
		for k := range affinity {
			if k != "enabled" {
				return ErrInvalidBackupConfig
			}
		}
		if raw, has := affinity["enabled"]; has {
			if _, ok := raw.(bool); !ok {
				return ErrInvalidBackupConfig
			}
		}
	}

	// outbound 是「域 → {credential, shared}」的映射
	if outbound, err := schemaObject(root, "outbound", false); err != nil {
		return err
	} else if outbound != nil {
		if len(outbound) > 256 {
			return ErrInvalidBackupConfig
		}
		for domainID, dit := range outbound {
			if domainID == "" || len(domainID) > 128 {
				return ErrInvalidBackupConfig
			}
			domains, ok := dit.(map[string]any)
			if !ok {
				return ErrInvalidBackupConfig
			}
			for k := range domains {
				if k != "credential" && k != "shared" {
					return ErrInvalidBackupConfig
				}
			}
			for _, name := range []string{"credential", "shared"} {
				if raw, has := domains[name]; has {
					policy, ok := raw.(map[string]any)
					if !ok {
						return ErrInvalidBackupConfig
					}
					if err := validateLimitPolicy(policy); err != nil {
						return err
					}
				}
			}
		}
	}

	return nil
}

// validateLimitPolicy 校验限流策略对象。
//
// 只允许 5 个字段，且必须是非负整数（对齐上游 Policy.fromJson）。
func validateLimitPolicy(p map[string]any) error {
	allowed := map[string]bool{
		"minIntervalMillis": true, "rpm": true, "maxInFlight": true,
		"maxQueue": true, "maxWaitMillis": true,
	}
	for k := range p {
		if !allowed[k] {
			return ErrInvalidBackupConfig
		}
	}
	for _, k := range []string{"minIntervalMillis", "rpm", "maxInFlight", "maxQueue", "maxWaitMillis"} {
		v, has := p[k]
		if !has {
			continue
		}
		n, ok := v.(float64)
		if !ok || n < 0 || n != float64(int64(n)) {
			return ErrInvalidBackupConfig
		}
	}
	return nil
}

// schemaObject 取一个必须是对象的字段。
func schemaObject(o map[string]any, key string, required bool) (map[string]any, error) {
	v, has := o[key]
	if !has {
		if required {
			return nil, ErrInvalidBackupConfig
		}
		return nil, nil
	}
	obj, ok := v.(map[string]any)
	if !ok {
		return nil, ErrInvalidBackupConfig
	}
	return obj, nil
}

// schemaArray 取一个必须是数组的字段。
func schemaArray(o map[string]any, key string, required bool) ([]any, error) {
	v, has := o[key]
	if !has {
		if required {
			return nil, ErrInvalidBackupConfig
		}
		return nil, nil
	}
	arr, ok := v.([]any)
	if !ok {
		return nil, ErrInvalidBackupConfig
	}
	return arr, nil
}

// schemaInteger 校验整数范围。
func schemaInteger(v any, min, max int64) error {
	n, ok := v.(float64)
	if !ok {
		return ErrInvalidBackupConfig
	}
	i := int64(n)
	if n != float64(i) || i < min || i > max {
		return fmt.Errorf("%w: 整数超出范围", ErrInvalidBackupConfig)
	}
	return nil
}

// trimSpace 去掉首尾空白。
func trimSpace(s string) string {
	start, end := 0, len(s)
	for start < end && (s[start] == ' ' || s[start] == '\t' || s[start] == '\n' || s[start] == '\r') {
		start++
	}
	for end > start && (s[end-1] == ' ' || s[end-1] == '\t' || s[end-1] == '\n' || s[end-1] == '\r') {
		end--
	}
	return s[start:end]
}
