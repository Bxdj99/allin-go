package qoder

import (
	"strings"
	"testing"
)

// 两个条件都满足才判额度拒答。
func TestDisabledModelConfirmed(t *testing.T) {
	listing := map[string]bool{"dfmodel": true}
	r := DisabledModel(listing, "dfmodel", []string{"800 / 800 credits"})
	if r == nil {
		t.Fatal("应判额度拒答")
	}
	if r.Status != QuotaStatus {
		t.Errorf("状态应为 %d，实际 %d", QuotaStatus, r.Status)
	}
	if r.Kind != QuotaKind {
		t.Errorf("类型应为 %q，实际 %q", QuotaKind, r.Kind)
	}
	if !strings.HasPrefix(r.Error, QuotaSaid) {
		t.Errorf("错误文案应以 %q 开头，实际 %q", QuotaSaid, r.Error)
	}
	if r.SignIn != "" {
		t.Error("额度问题不该标 sign_in")
	}
}

// 模型不在下线列表 → 不判。
func TestDisabledModelNotInListing(t *testing.T) {
	listing := map[string]bool{"other": true}
	if r := DisabledModel(listing, "dfmodel", []string{"800 / 800"}); r != nil {
		t.Error("模型未下线不该判")
	}
}

// 列表读不到（nil）→ 不判。
func TestDisabledModelNilListing(t *testing.T) {
	if r := DisabledModel(nil, "dfmodel", []string{"800 / 800"}); r != nil {
		t.Error("列表读不到不该判")
	}
}

// 额度读数缺失 → 不判。
func TestDisabledModelNoSpent(t *testing.T) {
	listing := map[string]bool{"dfmodel": true}
	if r := DisabledModel(listing, "dfmodel", nil); r != nil {
		t.Error("没有额度读数不该判")
	}
	if r := DisabledModel(listing, "dfmodel", []string{}); r != nil {
		t.Error("空额度列表不该判")
	}
	if r := DisabledModel(listing, "dfmodel", []string{"800 / 800", ""}); r != nil {
		t.Error("有空白读数不该判")
	}
}

// 模型名为空 → 不判。
func TestDisabledModelEmptyModel(t *testing.T) {
	listing := map[string]bool{"": true}
	if r := DisabledModel(listing, "  ", []string{"800 / 800"}); r != nil {
		t.Error("模型名为空不该判")
	}
}

// 多账号时文案要逐账号列出，且不泄露账号标识。
func TestDisabledModelMultipleAccounts(t *testing.T) {
	listing := map[string]bool{"dfmodel": true}
	r := DisabledModel(listing, "dfmodel", []string{"800 / 800 credits", "500 / 500 credits"})
	if r == nil {
		t.Fatal("应判")
	}
	if !strings.Contains(r.Error, "account 1:") || !strings.Contains(r.Error, "account 2:") {
		t.Errorf("多账号应逐条列出，实际 %q", r.Error)
	}
	if !strings.Contains(r.Error, "the accounts'") {
		t.Errorf("多账号应用复数措辞，实际 %q", r.Error)
	}
	// 不该出现 uid / 邮箱等标识
	if strings.Contains(r.Error, "@") {
		t.Errorf("文案不该含账号标识，实际 %q", r.Error)
	}
}

// 单账号文案。
func TestDisabledModelSingleAccount(t *testing.T) {
	listing := map[string]bool{"dfmodel": true}
	r := DisabledModel(listing, "dfmodel", []string{"800 / 800 credits"})
	if r == nil {
		t.Fatal("应判")
	}
	if !strings.Contains(r.Error, "the account's") {
		t.Errorf("单账号应用单数措辞，实际 %q", r.Error)
	}
	if strings.Contains(r.Error, "account 1:") {
		t.Errorf("单账号不该编号，实际 %q", r.Error)
	}
}

// SpentString 格式化。
func TestSpentString(t *testing.T) {
	cases := []struct {
		used, total float64
		want        string
	}{
		{800, 800, "800 / 800 credits"},
		{0, 500, "0 / 500 credits"},
		{12.5, 100, "12.5 / 100 credits"},
	}
	for _, c := range cases {
		if got := SpentString(c.used, c.total); got != c.want {
			t.Errorf("SpentString(%v,%v) 应为 %q，实际 %q", c.used, c.total, c.want, got)
		}
	}
}

// IsQuota 判断。
func TestQuotaRefusalIsQuota(t *testing.T) {
	if (&QuotaRefusal{Status: 429}).IsQuota() != true {
		t.Error("429 应判额度")
	}
	if (&QuotaRefusal{Status: 500}).IsQuota() != false {
		t.Error("500 不该判额度")
	}
	if (*QuotaRefusal)(nil).IsQuota() != false {
		t.Error("nil 不该判额度")
	}
}
