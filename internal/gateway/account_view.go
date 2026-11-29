package gateway

import (
	"allin/internal/config"
	"allin/internal/provider"
)

// 把 config.Account 投影成 provider.AllowanceAccount。
//
// 拆成独立文件是因为 allowance_api.go 和 credits_refresh.go 都要用它，
// 且都不该直接依赖 config 包的全部字段。
func toAllowanceAccount(a *config.Account, providerID string) *configAccountView {
	if a == nil {
		return nil
	}
	return &configAccountView{acc: &provider.AllowanceAccount{
		ID:       a.ID,
		Name:     a.Name,
		Type:     a.Type,
		Access:   a.Access,
		Token:    a.Key(),
		Refresh:  a.Refresh,
		UID:      a.UID,
		Domain:   a.Domain,
		Realm:    a.Realm,
		Device:   a.DeviceID,
		Expires:  a.Expires,
		Machine:  a.MachineID,
		PublicK:  a.PublicKey,
		PrivateK: a.PrivateKey,
	}}
}
