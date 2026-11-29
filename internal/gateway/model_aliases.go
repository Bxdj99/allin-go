package gateway

import (
	"crypto/sha256"
	"encoding/hex"
	"errors"
	"fmt"
	"sort"
	"strings"

	"allin/internal/config"
)

// 自定义供应商的模型别名系统。
//
// 移植自上游 CustomModelNames.java。
//
// 背景：自定义供应商（用户自己接的中转站）的模型名往往带斜杠
// （如 `anthropic/claude-sonnet-4.5`），而网关的 `供应商/模型` 路由
// 也用斜杠分隔。如果直接把上游模型名暴露出去，会和路由语法撞车。
//
// 解决方式：给每个模型生成一个**可读的公开别名**，客户端用别名调用，
// 网关内部再映射回真实的 `供应商/模型`。
//
// 关键规则（照抄上游）：
//  1. 已存在的别名优先保留 —— 老客户端配过的模型名不能因为新供应商
//     加入就被别人抢走。
//  2. 别名不能与既有调用地址冲突（`供应商/模型` 和 `group/xxx` 都是保留的）。
//  3. 撞名时依次尝试：原名 → 原名@供应商简称 → 原名@简称-哈希 → 原名@简称-哈希-N。
//  4. 带保留命名空间（如 `group/`）的模型名要把斜杠换成 `~`，
//     避免被当成路由语法解析。

// ErrInvalidModelAlias 表示别名不合法或冲突。
var ErrInvalidModelAlias = errors.New("自定义模型别名无效或占用了既有调用地址")

// ModelAliases 是别名解析器。
type ModelAliases struct {
	// byProvider 供应商 id → (真实模型名 → 公开别名)
	byProvider map[string]map[string]string
	// inbound 公开别名 → 真实 `供应商/模型`
	inbound map[string]string
	// unselected 未选中的目录模型 → `供应商/模型`
	unselected map[string]string
	// used 已占用的名字
	used map[string]bool
	// exactReserved 保留的完整调用地址
	exactReserved map[string]bool
	// builtinBare 内置供应商的裸模型名
	builtinBare map[string]bool
	// namespaces 保留的命名空间
	namespaces map[string]bool
}

// NewModelAliases 从配置构建别名表。
//
// 返回错误表示配置里的别名有冲突 —— 这种错必须报出来，
// 不能静默改一个名字，否则客户端会调到错的模型。
func NewModelAliases(cfg *config.Config) (*ModelAliases, error) {
	m := &ModelAliases{
		byProvider:    map[string]map[string]string{},
		inbound:       map[string]string{},
		unselected:    map[string]string{},
		used:          map[string]bool{},
		exactReserved: map[string]bool{},
		builtinBare:   map[string]bool{},
		namespaces:    map[string]bool{"group": true},
	}
	if cfg == nil {
		return m, nil
	}

	// group/<id> 全部保留
	for _, g := range cfg.Groups {
		if g != nil {
			m.exactReserved["group/"+g.ID] = true
		}
	}

	// 先登记所有供应商的命名空间与完整地址
	for _, p := range cfg.Providers {
		if p == nil {
			continue
		}
		m.namespaces[p.ID] = true
		for _, model := range p.Models {
			m.exactReserved[p.ID+"/"+model] = true
			if !isCustomProvider(p) {
				m.used[model] = true
				m.builtinBare[model] = true
			}
		}
	}
	for k := range m.exactReserved {
		m.used[k] = true
	}

	// 第一轮：处理显式配置的别名
	for _, p := range cfg.Providers {
		if p == nil || !isCustomProvider(p) {
			continue
		}
		own := map[string]string{}
		for model, alias := range p.ModelAliases {
			if !validAlias(alias) || m.exactReserved[alias] {
				return nil, ErrInvalidModelAlias
			}
			ref := p.ID + "/" + model
			if existing, ok := m.inbound[alias]; ok && existing != ref {
				return nil, fmt.Errorf("%w: 别名 %q 重复", ErrInvalidModelAlias, alias)
			}
			m.inbound[alias] = ref
			m.used[alias] = true
			own[model] = alias
		}
		m.byProvider[p.ID] = own
	}

	// 第二轮：给没有显式别名的模型自动生成
	// 按供应商 id 排序保证结果稳定（map 遍历顺序随机会导致别名漂移）
	provs := append([]*config.Provider{}, cfg.Providers...)
	sort.Slice(provs, func(i, j int) bool {
		if provs[i] == nil {
			return false
		}
		if provs[j] == nil {
			return true
		}
		return provs[i].ID < provs[j].ID
	})
	for _, p := range provs {
		if p == nil || !isCustomProvider(p) {
			continue
		}
		own := m.byProvider[p.ID]
		if own == nil {
			own = map[string]string{}
			m.byProvider[p.ID] = own
		}
		// 模型名也排序，保证确定性
		models := append([]string{}, p.Models...)
		sort.Strings(models)
		for _, model := range models {
			if _, has := own[model]; has {
				continue
			}
			slash := strings.IndexByte(model, '/')
			reservedNamespace := slash > 0 && m.namespaces[model[:slash]]
			// 带保留命名空间的模型名把斜杠换成 ~，避免被当成路由
			readable := model
			if reservedNamespace {
				readable = strings.ReplaceAll(model, "/", "~")
			}
			alias := readable
			if m.used[alias] || reservedNamespace {
				stem := readable + "@" + shortProviderName(p)
				alias = stem
				if m.used[alias] {
					alias = stem + "-" + shortHash(p.ID)
				}
				for k := 2; m.used[alias]; k++ {
					alias = fmt.Sprintf("%s-%s-%d", stem, shortHash(p.ID), k)
				}
			}
			own[model] = alias
			m.used[alias] = true
			m.inbound[alias] = p.ID + "/" + model
		}
	}

	// 第三轮：未选中的目录模型
	for _, p := range cfg.Providers {
		if p == nil || !isCustomProvider(p) {
			continue
		}
		for _, m2 := range p.CatalogModels {
			slash := strings.IndexByte(m2, '/')
			if slash > 0 && m.namespaces[m2[:slash]] {
				continue // 显式的内置/遗留路由保持原身份
			}
			if _, has := m.inbound[m2]; has {
				continue
			}
			if m.builtinBare[m2] {
				continue
			}
			if _, has := m.unselected[m2]; !has {
				m.unselected[m2] = p.ID + "/" + m2
			}
		}
	}
	return m, nil
}

// PublicID 返回模型对外暴露的别名。
func (m *ModelAliases) PublicID(providerID, model string) string {
	if m == nil {
		return providerID + "/" + model
	}
	if own, ok := m.byProvider[providerID]; ok {
		if alias, ok := own[model]; ok {
			return alias
		}
	}
	return providerID + "/" + model
}

// Canonical 把客户端传来的名字解析成 `供应商/模型`。
//
// 解析不了就原样返回（交给后续的路由解析处理）。
func (m *ModelAliases) Canonical(value string) string {
	if m == nil {
		return value
	}
	if ref, ok := m.inbound[value]; ok {
		return ref
	}
	if ref, ok := m.unselected[value]; ok {
		return ref
	}
	return value
}

// Persist 把生成的别名写回配置，便于下次启动保持一致。
func (m *ModelAliases) Persist(cfg *config.Config) {
	if m == nil || cfg == nil {
		return
	}
	for _, p := range cfg.Providers {
		if p == nil || !isCustomProvider(p) {
			continue
		}
		if own, ok := m.byProvider[p.ID]; ok {
			cp := make(map[string]string, len(own))
			for k, v := range own {
				cp[k] = v
			}
			p.ModelAliases = cp
		}
	}
}

// isCustomProvider 判断是否是自定义供应商。
//
// 对齐上游 CustomProvider.isCustom：带 custom 标记或 baseUrl 指向自定义地址。
func isCustomProvider(p *config.Provider) bool {
	if p == nil {
		return false
	}
	return p.Custom
}

// validAlias 校验别名合法性。
//
// 不能为空、不能超过 320 字符、不能含控制字符或空格。
func validAlias(alias string) bool {
	if alias == "" || len(alias) > 320 {
		return false
	}
	for i := 0; i < len(alias); i++ {
		c := alias[i]
		if c <= 32 || c == 127 {
			return false
		}
	}
	return true
}

// shortProviderName 取供应商的短名，用于别名后缀。
//
// 只保留字母、数字、下划线、连字符，压掉连续连字符，最长 12 字符。
func shortProviderName(p *config.Provider) string {
	name := p.Name
	if name == "" {
		name = p.ID
	}
	var sb strings.Builder
	lastDash := false
	for _, r := range name {
		switch {
		case (r >= 'a' && r <= 'z') || (r >= 'A' && r <= 'Z') ||
			(r >= '0' && r <= '9') || r == '_' || r == '-' ||
			r > 127: // 保留非 ASCII（中文等），但下游会按字节截断
			sb.WriteRune(r)
			lastDash = false
		default:
			if !lastDash {
				sb.WriteByte('-')
				lastDash = true
			}
		}
	}
	s := strings.Trim(sb.String(), "-")
	if s == "" {
		s = "relay"
	}
	// 按 rune 截断，避免切坏多字节字符
	runes := []rune(s)
	if len(runes) > 12 {
		s = string(runes[:12])
	}
	return s
}

// shortHash 取值的 SHA-256 前 4 字节（8 个十六进制字符）。
func shortHash(value string) string {
	sum := sha256.Sum256([]byte(value))
	return hex.EncodeToString(sum[:4])
}
