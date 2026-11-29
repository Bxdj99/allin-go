package provider

import (
	"context"

	"allin/internal/provider/loomy"
	"allin/internal/provider/workbuddy"
)

// 把已有的 provider 实现桥接到统一额度层。
//
// 这些家早就有自己的查询函数，只是形状各不相同（有的返回结构体、
// 有的返回 map），这里做薄包装，不重复实现协议。

// workbuddyCredit 是 workbuddy 积分查询的精简结果。
type workbuddyCredit struct {
	Remaining float64
	ResetAt   int64 // Unix 秒
}

// workbuddyCredits 调用 workbuddy 包的积分接口。
func workbuddyCredits(ctx context.Context, uid, token, domain, realm string) (*workbuddyCredit, error) {
	global := realm == "global"
	cust := workbuddy.NewCustomer(uid, token, domain, "", "", global)
	sum, err := workbuddy.GetCredits(ctx, cust)
	if err != nil {
		return nil, err
	}
	if sum == nil {
		return nil, nil
	}
	return &workbuddyCredit{Remaining: sum.Remaining}, nil
}

// loomyAccountShim 是 loomy.Account 的最小投影。
type loomyAccountShim struct {
	ID        string
	Name      string
	Token     string
	ExpiresAt int64
}

// loomyUsage 调用 loomy 包的积分接口。
func loomyUsage(ctx context.Context, a *loomyAccountShim) (*loomy.Wallets, error) {
	if a == nil {
		return nil, nil
	}
	acc := &loomy.Account{ID: a.ID, Name: a.Name, Token: a.Token, ExpiresAt: a.ExpiresAt}
	return loomy.Usage(ctx, acc)
}
