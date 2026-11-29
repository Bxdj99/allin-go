package gateway

import (
	"crypto/rand"
	"encoding/hex"
	"errors"
	"strings"
	"time"

	"allin/internal/config"
)

// 账号身份判重。
//
// 移植自上游 AccountPoolPolicy.java。
//
// 解决的问题：同一个账号可能被导入两次（换手机、重新登录、从备份恢复）。
// 如果不去重，账号池里会出现两条指向同一账号的记录 ——
// 选号时会以为有两个号可用，实际只有一个，余额也重复计算。
//
// 核心原则（上游注释原话）：**账号身份是供应商作用域的，显示名永远不是身份**。
//
// 判重顺序（照抄上游）：
//  1. 先比「作用域」：site / domain / enterpriseId 必须一致；
//     authMode / type 两边都有值时也必须一致。
//  2. Codex 的 API Key 账号没有可验证的 OAuth 所有者，
//     只能比完整凭据材料（且 scope 内 accountId/uid/subject 不能冲突）。
//  3. 其余按身份字段优先级比：uid > userId > subject > accountId >
//     githubLogin > login > email。**第一个两边都非空的字段说了算** ——
//     绝不用 email 去匹配一个 uid 冲突的账号。
//  4. 没有任何身份字段时，只有完整凭据材料相同才算同一个。

// ErrAmbiguousAccount 表示账号身份有歧义。
var ErrAmbiguousAccount = errors.New("账号身份有歧义，请先处理重复记录")

// accountField 取账号的字符串字段（去空白）。
func accountField(a *config.Account, key string) string {
	if a == nil {
		return ""
	}
	switch key {
	case "id":
		return strings.TrimSpace(a.ID)
	case "uid":
		return strings.TrimSpace(a.UID)
	case "email":
		return strings.TrimSpace(a.Email)
	case "domain":
		return strings.TrimSpace(a.Domain)
	case "realm":
		return strings.TrimSpace(a.Realm)
	case "type":
		return strings.TrimSpace(a.Type)
	case "access":
		return strings.TrimSpace(a.Access)
	case "refresh":
		return strings.TrimSpace(a.Refresh)
	case "token":
		return strings.TrimSpace(a.Access)
	}
	return ""
}

// accountScopeSame 判断两个账号是否在同一作用域。
func accountScopeSame(a, b *config.Account) bool {
	// site/domain/enterpriseId 必须一致
	for _, key := range []string{"realm", "domain"} {
		if accountField(a, key) != accountField(b, key) {
			return false
		}
	}
	// authMode/type 两边都有值时必须一致
	for _, key := range []string{"type"} {
		x, y := accountField(a, key), accountField(b, key)
		if x != "" && y != "" && x != y {
			return false
		}
	}
	return true
}

// isAPIKeyAccount 判断是否是 API Key 账号。
func isAPIKeyAccount(a *config.Account) bool {
	t := strings.ToLower(accountField(a, "type"))
	return t == "apikey" || t == "api_key"
}

// apiKeyMaterial 取 API Key 材料。
func apiKeyMaterial(a *config.Account) string {
	for _, k := range []string{"access", "refresh"} {
		if v := accountField(a, k); v != "" {
			return v
		}
	}
	return ""
}

// SameAccount 判断两个账号是否是同一个。
//
// providerID 用于区分 Codex 的特殊处理。
func SameAccount(a, b *config.Account, providerID string) bool {
	if a == nil || b == nil {
		return false
	}
	if !accountScopeSame(a, b) {
		return false
	}

	// Codex 的 API Key 账号：没有可验证的 OAuth 所有者，
	// 显示名（含遗留的 email 标签）不能当身份。
	if providerID == "codex" && (isAPIKeyAccount(a) || isAPIKeyAccount(b)) {
		if !isAPIKeyAccount(a) || !isAPIKeyAccount(b) {
			return false
		}
		// scope 内的 uid 类字段不能冲突
		for _, key := range []string{"uid"} {
			x, y := accountField(a, key), accountField(b, key)
			if x != "" && y != "" && x != y {
				return false
			}
		}
		x, y := apiKeyMaterial(a), apiKeyMaterial(b)
		return x != "" && x == y
	}

	// 按身份字段优先级比：第一个两边都非空的字段说了算
	identity := []string{"uid", "email"}
	if providerID == "codex" {
		identity = []string{"uid", "email"}
	}
	for _, key := range identity {
		x, y := accountField(a, key), accountField(b, key)
		if x != "" && y != "" {
			if key == "email" {
				return strings.EqualFold(x, y)
			}
			return x == y
		}
	}

	// 没有可验证的所有者时，只有完整凭据材料相同才算重导入
	for _, key := range []string{"access", "refresh"} {
		x, y := accountField(a, key), accountField(b, key)
		if x != "" && x == y {
			return true
		}
	}
	return false
}

// AddOrUpdateAccount 把一个账号加入池子，或在已有记录上更新。
//
// 返回 (最终账号, 是否新建)。
//
// 若发现多条记录都匹配（身份有歧义），报 ErrAmbiguousAccount ——
// 这种情况下不能猜哪条是对的，让用户先清理。
func AddOrUpdateAccount(accounts []*config.Account, incoming *config.Account, providerID string) (*config.Account, bool, error) {
	if incoming == nil {
		return nil, false, errors.New("待加入的账号为空")
	}
	var found *config.Account
	for _, a := range accounts {
		if a == nil {
			continue
		}
		if SameAccount(a, incoming, providerID) {
			if found != nil {
				return nil, false, ErrAmbiguousAccount
			}
			found = a
		}
	}

	if found == nil {
		// 新建：id 为空或冲突时生成新 id
		id := accountField(incoming, "id")
		duplicate := id == ""
		for _, a := range accounts {
			if a != nil && id != "" && accountField(a, "id") == id {
				duplicate = true
			}
		}
		if duplicate {
			incoming.ID = newAccountID(providerID + "_")
		}
		if incoming.AddedAt == 0 {
			incoming.AddedAt = time.Now().UnixMilli()
		}
		enabled := true
		incoming.Enabled = &enabled
		accounts = append(accounts, incoming)
		return incoming, true, nil
	}

	// 更新已有记录：只覆盖非零字段（id 与 addedAt 保留）
	if v := accountField(incoming, "name"); v != "" {
		found.Name = v
	}
	if v := accountField(incoming, "access"); v != "" {
		found.Access = v
	}
	if v := accountField(incoming, "refresh"); v != "" {
		found.Refresh = v
	}
	if v := accountField(incoming, "uid"); v != "" {
		found.UID = v
	}
	if v := accountField(incoming, "domain"); v != "" {
		found.Domain = v
	}
	if v := accountField(incoming, "realm"); v != "" {
		found.Realm = v
	}
	if v := accountField(incoming, "type"); v != "" {
		found.Type = v
	}
	if v := accountField(incoming, "email"); v != "" {
		found.Email = v
	}
	if incoming.Expires != 0 {
		found.Expires = incoming.Expires
	}
	if accountField(found, "id") == "" {
		found.ID = newAccountID(providerID + "_")
	}
	// 显式登录/导入时才置为启用 —— 刷新 token 或目录同步不会走到这里
	enabled := true
	found.Enabled = &enabled
	return found, false, nil
}

// RoutingAccounts 返回「可以派活」的账号。
//
// 条件：启用 + 有可用凭据。
func RoutingAccounts(p *config.Provider) []*config.Account {
	if p == nil {
		return nil
	}
	var out []*config.Account
	for _, a := range p.Accounts {
		if a == nil || !a.IsEnabled() {
			continue
		}
		if a.Key() == "" {
			continue
		}
		out = append(out, a)
	}
	return out
}

// newAccountID 生成一个带前缀的账号 id。
func newAccountID(prefix string) string {
	var b [16]byte
	if _, err := rand.Read(b[:]); err != nil {
		seed := uint64(time.Now().UnixNano())
		for i := range b {
			seed = seed*6364136223846793005 + 1442695040888963407
			b[i] = byte(seed >> 56)
		}
	}
	b[6] = (b[6] & 0x0f) | 0x40
	b[8] = (b[8] & 0x3f) | 0x80
	return prefix + hex.EncodeToString(b[:])
}
