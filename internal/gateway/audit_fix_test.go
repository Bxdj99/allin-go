package gateway

import (
	"archive/zip"
	"crypto/ed25519"
	"crypto/rand"
	"encoding/hex"
	"os"
	"path/filepath"
	"testing"

	"allin/internal/config"
)

// makeTestModuleZip 造一个结构完整的最小模块包。
func makeTestModuleZip(t *testing.T, dir string) string {
	t.Helper()
	path := filepath.Join(dir, "mod.zip")
	f, err := os.Create(path)
	if err != nil {
		t.Fatal(err)
	}
	zw := zip.NewWriter(f)
	write := func(name string, data []byte) {
		w, err := zw.Create(name)
		if err != nil {
			t.Fatal(err)
		}
		if _, err := w.Write(data); err != nil {
			t.Fatal(err)
		}
	}
	write("module.prop", []byte("id=allin\nversion=v9.9.9-go\n"))
	// 最小 AArch64 ELF64 头：魔数 + class 2 + e_machine 0xB7。
	elf := make([]byte, 64)
	copy(elf, "\x7fELF")
	elf[4] = 2
	elf[18] = 0xB7
	write("bin/allin", elf)
	for _, name := range updateRequiredEntries {
		if name == "module.prop" || name == "bin/allin" {
			continue
		}
		write(name, []byte("#!/system/bin/sh\n"))
	}
	if err := zw.Close(); err != nil {
		t.Fatal(err)
	}
	if err := f.Close(); err != nil {
		t.Fatal(err)
	}
	return path
}

func TestVerifyUpdateArchiveGoodAndTampered(t *testing.T) {
	dir := t.TempDir()
	pub, priv, err := ed25519.GenerateKey(rand.Reader)
	if err != nil {
		t.Fatal(err)
	}
	zipPath := makeTestModuleZip(t, dir)
	data, err := os.ReadFile(zipPath)
	if err != nil {
		t.Fatal(err)
	}
	sig := ed25519.Sign(priv, data)
	sigPath := filepath.Join(dir, "mod.zip.sig")
	if err := os.WriteFile(sigPath, sig, 0o600); err != nil {
		t.Fatal(err)
	}

	ver, err := verifyUpdateArchiveWithKey(zipPath, sigPath, hex.EncodeToString(pub))
	if err != nil {
		t.Fatalf("合法包应通过: %v", err)
	}
	if ver != "v9.9.9-go" {
		t.Fatalf("版本 = %q", ver)
	}

	// 篡改一个字节必须拒绝。
	bad := append([]byte{}, data...)
	bad[len(bad)-1] ^= 0xff
	badPath := filepath.Join(dir, "bad.zip")
	if err := os.WriteFile(badPath, bad, 0o600); err != nil {
		t.Fatal(err)
	}
	if _, err := verifyUpdateArchiveWithKey(badPath, sigPath, hex.EncodeToString(pub)); err == nil {
		t.Fatal("篡改包不应通过验签")
	}

	// 换一把密钥签也必须拒绝。
	_, otherPriv, _ := ed25519.GenerateKey(rand.Reader)
	otherSig := ed25519.Sign(otherPriv, data)
	otherPath := filepath.Join(dir, "other.sig")
	_ = os.WriteFile(otherPath, otherSig, 0o600)
	if _, err := verifyUpdateArchiveWithKey(zipPath, otherPath, hex.EncodeToString(pub)); err == nil {
		t.Fatal("非受信密钥签的包不应通过")
	}
}

func TestVerifyUpdateArchiveRejectsMissingEntry(t *testing.T) {
	dir := t.TempDir()
	path := filepath.Join(dir, "mod.zip")
	f, _ := os.Create(path)
	zw := zip.NewWriter(f)
	w, _ := zw.Create("module.prop")
	_, _ = w.Write([]byte("id=allin\nversion=v1\n"))
	_ = zw.Close()
	_ = f.Close()

	pub, priv, _ := ed25519.GenerateKey(rand.Reader)
	data, _ := os.ReadFile(path)
	sigPath := filepath.Join(dir, "mod.zip.sig")
	_ = os.WriteFile(sigPath, ed25519.Sign(priv, data), 0o600)
	if _, err := verifyUpdateArchiveWithKey(path, sigPath, hex.EncodeToString(pub)); err == nil {
		t.Fatal("缺少必要文件应被拒绝")
	}
}

// 保存失败时不能发布内存配置（D01）。
func TestStoreSaveFailureKeepsPublishedConfig(t *testing.T) {
	dir := t.TempDir()
	store, err := config.NewStore(filepath.Join(dir, "config.json"))
	if err != nil {
		t.Fatal(err)
	}
	before := store.Snapshot()

	// 把主文件路径指到一个「父级是普通文件」的位置，MkdirAll 必失败。
	// 把 .tmp 路径建成目录：写临时文件必失败（对 root 也成立）。
	tmpPath := filepath.Join(dir, "config.json.tmp")
	if err := os.MkdirAll(tmpPath, 0o700); err != nil {
		t.Fatal(err)
	}
	next := store.Snapshot()
	next.Server.Port = 12345
	if err := store.Save(next); err == nil {
		t.Fatal("写盘应失败")
	}
	after := store.Snapshot()
	if after.Server.Port != before.Server.Port {
		t.Fatalf("保存失败后内存配置不应变化：%d → %d", before.Server.Port, after.Server.Port)
	}
}

// Key 配额必须按「已结算 + 已预留」判断，并在结算时多退少补（Q07/Q08）。
func TestKeyUsageReservationLifecycle(t *testing.T) {
	k := &config.APIKey{ID: "audit-test-key", QuotaTokens: 10}
	r1, err := reserveKeyUsage(k, 6)
	if err != nil {
		t.Fatalf("首次预留应成功: %v", err)
	}
	if _, err := reserveKeyUsage(k, 6); err == nil {
		t.Fatal("并发预留超出上限时应拒绝")
	}
	// 实际只用了 3：多退少补后累计 3。
	r1.settle(3)
	if used, _ := keyUsageTotals(k.ID); used != 3 {
		t.Fatalf("结算后已用 = %d，应为 3", used)
	}
	// 现在还能再预留 6（3+6=9 <= 10）。
	r2, err := reserveKeyUsage(k, 6)
	if err != nil {
		t.Fatalf("结算后应可再次预留: %v", err)
	}
	r2.cancel() // 失败请求归还预留，不计用量
	if used, _ := keyUsageTotals(k.ID); used != 3 {
		t.Fatalf("取消预留后已用 = %d，应为 3", used)
	}
}

// 聚合器必须区分「正常结束」与「截断/错误帧」（N10）。
func TestAggregateSSECheckedRejectsTruncated(t *testing.T) {
	truncated := []byte("data: {\"choices\":[{\"index\":0,\"delta\":{\"content\":\"半\"}}]}\n\n")
	if out, ok := aggregateSSEToCompletionChecked(truncated, "m"); ok || out != nil {
		t.Fatal("缺少终止帧的流不应被当作完整响应")
	}
	withDone := []byte("data: {\"choices\":[{\"index\":0,\"delta\":{\"content\":\"完\"},\"finish_reason\":\"stop\"}]}\n\ndata: [DONE]\n\n")
	if out, ok := aggregateSSEToCompletionChecked(withDone, "m"); !ok || len(out) == 0 {
		t.Fatal("带终止帧的流应聚合成功")
	}
	withErr := []byte("data: {\"error\":{\"message\":\"boom\"}}\n\ndata: [DONE]\n\n")
	if _, ok := aggregateSSEToCompletionChecked(withErr, "m"); ok {
		t.Fatal("含错误帧的流不应记成功")
	}
}
