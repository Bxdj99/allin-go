package gateway

import (
	"crypto/hmac"
	"crypto/sha256"
	"encoding/hex"
	"errors"
	"fmt"
	"strconv"
	"strings"
)

// 配置的脱敏视图与恢复。
//
// 移植自上游 ConfigurationView.java。
//
// 用途：面板要把配置发给浏览器展示，但配置里有大量凭据。
// 直接发原值等于把 token 交给浏览器；完全不发又没法编辑。
//
// 做法：把每个敏感字段替换成一个 **HMAC 引用**（形如
// `allin-secret-ref:<hex>`），浏览器看到的是引用而不是原值。
// 用户改完配置提交回来时，网关再用引用反查出原值 —— 只要引用没被篡改。
//
// 关键设计（照抄上游）：
//
//  1. **引用绑定路径**：HMAC 的输入包含字段路径，
//     所以 A 账号的 token 引用不能拿去冒充 B 账号的 token
//     （否则攻击者可以把一个低权限账号的引用粘到高权限账号上）。
//
//  2. **恢复时校验引用有效性**：把提交回来的引用与「当前配置里该路径的
//     真实值」重新算一遍 HMAC，两者必须一致。不一致就报错 ——
//     这说明引用是伪造的或已过期（配置被别人改过）。
//
//  3. **敏感字段名白名单**：用精确匹配而不是「名字含 key」这种模糊规则，
//     否则会把公钥、key id、provider 的 keys 池也脱敏掉。
//
//  4. **数组元素按 id 匹配**：providers/accounts 数组按 id 对齐，
//     不靠下标 —— 顺序变化时下标会错位，把 A 的凭据套到 B 上。

// SecretRefPrefix 是脱敏引用的前缀。
const SecretRefPrefix = "allin-secret-ref:"

// ErrInvalidSecretRef 表示引用无效或已过期。
var ErrInvalidSecretRef = errors.New("无效或已过期的凭据引用")

// configSecretField 判断字段名是否是敏感字段。
//
// 用精确匹配：模糊规则会误伤公钥、key id 和 keys 池。
func configSecretField(key string) bool {
	normalized := strings.ToLower(key)
	normalized = strings.ReplaceAll(normalized, "_", "")
	normalized = strings.ReplaceAll(normalized, "-", "")

	if strings.HasSuffix(normalized, "token") ||
		strings.HasSuffix(normalized, "secret") ||
		normalized == "devicerefresh" {
		return true
	}
	switch normalized {
	case "token", "access", "accesstoken", "refresh",
		"refreshtoken", "jwt", "giftjwt", "apikey", "authkey",
		"password", "passwd", "secret", "clientsecret",
		"idtoken", "cookie", "authorization", "sessionid", "session",
		"sid", "credential", "accesskey", "privatekey",
		// Trae 的设备绑定把 PEM 私钥和公钥放在一起，只有私钥是秘密
		"deviceprivatekey":
		return true
	}
	return false
}

// pathPart 构造路径片段。
//
// 带长度前缀，防止 "a"+"bc" 与 "ab"+"c" 拼出同一个路径。
func pathPart(tag, value string) string {
	return "/" + tag + strconv.Itoa(len(value)) + ":" + value
}

// secretRef 为「路径 + 值」生成一个 HMAC 引用。
func secretRef(salt, path, value string) string {
	mac := hmac.New(sha256.New, []byte(salt))
	mac.Write([]byte(pathPart("p", path)))
	mac.Write([]byte(pathPart("v", value)))
	return SecretRefPrefix + hex.EncodeToString(mac.Sum(nil))
}

// isSecretRef 判断字符串是否是引用。
func isSecretRef(s string) bool {
	return strings.HasPrefix(s, SecretRefPrefix)
}

// RedactConfig 把配置里的敏感字段替换成引用。
//
// salt 必须私密且稳定 —— 换了 salt 之后旧引用全部失效（这是刻意的）。
func RedactConfig(source map[string]any, salt string) (map[string]any, error) {
	if source == nil || salt == "" {
		return nil, errors.New("配置与私密 salt 都是必需的")
	}
	out, err := transformConfig(source, nil, "", salt, false, false, false)
	if err != nil {
		return nil, err
	}
	m, ok := out.(map[string]any)
	if !ok {
		return nil, errors.New("配置根必须是对象")
	}
	return m, nil
}

// RestoreConfig 用引用反查出原值，恢复完整配置。
//
// incoming 是用户提交回来的（含引用的）配置；
// current 是当前真实配置（用来查原值并校验引用）。
func RestoreConfig(incoming, current map[string]any, salt string) (map[string]any, error) {
	if incoming == nil || salt == "" {
		return nil, errors.New("配置与私密 salt 都是必需的")
	}
	if current == nil {
		return nil, errors.New("需要当前配置才能恢复")
	}
	out, err := transformConfig(incoming, current, "", salt, true, false, false)
	if err != nil {
		return nil, err
	}
	m, ok := out.(map[string]any)
	if !ok {
		return nil, errors.New("配置根必须是对象")
	}
	return m, nil
}

// transformConfig 递归处理配置。
func transformConfig(value, current any, path, salt string, restoring, secret, keys bool) (any, error) {
	switch v := value.(type) {
	case string:
		if restoring && isSecretRef(v) {
			// 必须是敏感字段、当前值必须是字符串且非空、引用必须与真实值算出来的一致
			cur, ok := current.(string)
			if !secret || !ok || cur == "" {
				return nil, ErrInvalidSecretRef
			}
			expected := secretRef(salt, path, cur)
			if !hmac.Equal([]byte(v), []byte(expected)) {
				return nil, ErrInvalidSecretRef
			}
			return cur, nil
		}
		if !restoring && secret && v != "" {
			return secretRef(salt, path, v), nil
		}
		return v, nil

	case map[string]any:
		out := make(map[string]any, len(v))
		old, _ := current.(map[string]any)
		for key, val := range v {
			isKeys := strings.EqualFold(key, "keys")
			if _, ok := val.([]any); !ok {
				isKeys = false
			}
			var oldVal any
			if old != nil {
				oldVal = old[key]
			}
			childSecret := secret || configSecretField(key) ||
				strings.HasSuffix(path, pathPart("f", "headers")) ||
				(keys && strings.EqualFold(key, "key")) ||
				(strings.Contains(path, pathPart("d", "zcode")) &&
					(key == "plan" || key == "gift"))
			res, err := transformConfig(val, oldVal, path+pathPart("f", key), salt, restoring, childSecret, isKeys)
			if err != nil {
				return nil, err
			}
			out[key] = res
		}
		return out, nil

	case []any:
		old, _ := current.([]any)
		if keys {
			return transformKeys(v, old, path, salt, restoring)
		}
		// providers/accounts 数组按 id 对齐
		identities := strings.HasSuffix(path, pathPart("f", "providers")) ||
			strings.HasSuffix(path, pathPart("f", "accounts"))
		if identities {
			if err := checkConfigIDs(v); err != nil {
				return nil, err
			}
			if old != nil {
				if err := checkConfigIDs(old); err != nil {
					return nil, err
				}
			}
		}
		out := make([]any, 0, len(v))
		for i, item := range v {
			var previous any
			if old != nil && i < len(old) {
				previous = old[i]
			}
			var id string
			if identities {
				id = configItemID(item)
			}
			if id != "" {
				previous = findConfigByID(old, id)
			}
			itemPath := path
			if id == "" {
				itemPath += pathPart("i", strconv.Itoa(i))
			} else {
				itemPath += pathPart("d", id)
			}
			res, err := transformConfig(item, previous, itemPath, salt, restoring, keys, keys)
			if err != nil {
				return nil, err
			}
			out = append(out, res)
		}
		return out, nil
	}
	return value, nil
}

// transformKeys 处理 keys 数组（元素是字符串或含 key 字段的对象）。
//
// 引用只依赖「容器 + 字段」，与元素顺序无关。
func transformKeys(array, old []any, path, salt string, restoring bool) ([]any, error) {
	out := make([]any, 0, len(array))
	for _, item := range array {
		switch v := item.(type) {
		case string:
			ref, err := keyValue(v, old, path+pathPart("k", "string"), "", salt, restoring)
			if err != nil {
				return nil, err
			}
			out = append(out, ref)
		case map[string]any:
			obj := make(map[string]any, len(v))
			for name, field := range v {
				if strings.EqualFold(name, "key") {
					if s, ok := field.(string); ok {
						ref, err := keyValue(s, old, path+pathPart("k", "object")+pathPart("f", name), name, salt, restoring)
						if err != nil {
							return nil, err
						}
						obj[name] = ref
						continue
					}
				}
				obj[name] = field
			}
			out = append(out, obj)
		default:
			out = append(out, item)
		}
	}
	return out, nil
}

// keyValue 处理 keys 数组里的单个值。
//
// 恢复时按「该引用能否由 old 里某个值算出来」反查 ——
// 这样即使数组顺序变了也能对上。
func keyValue(value string, old []any, path, fieldName, salt string, restoring bool) (string, error) {
	if restoring && isSecretRef(value) {
		for _, candidate := range old {
			switch c := candidate.(type) {
			case string:
				if hmac.Equal([]byte(value), []byte(secretRef(salt, path, c))) {
					return c, nil
				}
			case map[string]any:
				if fieldName == "" {
					continue
				}
				for name, fv := range c {
					if !strings.EqualFold(name, fieldName) {
						continue
					}
					if s, ok := fv.(string); ok {
						if hmac.Equal([]byte(value), []byte(secretRef(salt, path, s))) {
							return s, nil
						}
					}
				}
			}
		}
		return "", ErrInvalidSecretRef
	}
	if !restoring && value != "" {
		return secretRef(salt, path, value), nil
	}
	return value, nil
}

// configItemID 取数组元素的 id。
func configItemID(item any) string {
	m, ok := item.(map[string]any)
	if !ok {
		return ""
	}
	if s, ok := m["id"].(string); ok {
		return s
	}
	return ""
}

// findConfigByID 按 id 在旧数组里找元素。
func findConfigByID(array []any, id string) any {
	for _, item := range array {
		if m, ok := item.(map[string]any); ok {
			if s, _ := m["id"].(string); s == id {
				return item
			}
		}
	}
	return nil
}

// checkConfigIDs 校验数组元素的 id 唯一且非空。
func checkConfigIDs(array []any) error {
	seen := map[string]bool{}
	for i, item := range array {
		id := configItemID(item)
		if id == "" {
			return fmt.Errorf("第 %d 个元素缺少 id", i)
		}
		if seen[id] {
			return fmt.Errorf("id 重复: %s", id)
		}
		seen[id] = true
	}
	return nil
}
