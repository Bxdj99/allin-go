package gateway

import (
	"errors"
	"os"
	"path/filepath"
	"strings"
	"testing"
)

// 超过上限要报错，不截断。
func TestReadBackupTooLarge(t *testing.T) {
	big := strings.Repeat("x", 200)
	if _, err := ReadBackup(strings.NewReader(big), 100); !errors.Is(err, ErrBackupTooLarge) {
		t.Errorf("应报 ErrBackupTooLarge，实际 %v", err)
	}
}

// 恰好等于上限要放行。
func TestReadBackupExactLimit(t *testing.T) {
	body := strings.Repeat("x", 100)
	got, err := ReadBackup(strings.NewReader(body), 100)
	if err != nil {
		t.Fatalf("应放行，实际 %v", err)
	}
	if len(got) != 100 {
		t.Errorf("应读 100 字节，实际 %d", len(got))
	}
}

// nil reader 要报错。
func TestReadBackupNil(t *testing.T) {
	if _, err := ReadBackup(nil, 100); err == nil {
		t.Error("nil 应报错")
	}
}

// 无效上限要报错。
func TestReadBackupInvalidLimit(t *testing.T) {
	if _, err := ReadBackup(strings.NewReader("x"), 0); err == nil {
		t.Error("上限 0 应报错")
	}
}

// 文件超过上限时提前拒绝（不读内容）。
func TestReadBackupFileTooLarge(t *testing.T) {
	dir := t.TempDir()
	path := filepath.Join(dir, "big.bak")
	if err := os.WriteFile(path, []byte(strings.Repeat("x", 500)), 0o600); err != nil {
		t.Fatal(err)
	}
	if _, err := ReadBackupFile(path, 100); !errors.Is(err, ErrBackupTooLarge) {
		t.Errorf("应报 ErrBackupTooLarge，实际 %v", err)
	}
}

// 正常读取文件。
func TestReadBackupFileOK(t *testing.T) {
	dir := t.TempDir()
	path := filepath.Join(dir, "ok.bak")
	content := []byte(`{"providers":[]}`)
	if err := os.WriteFile(path, content, 0o600); err != nil {
		t.Fatal(err)
	}
	got, err := ReadBackupFile(path, 1024)
	if err != nil {
		t.Fatalf("应成功，实际 %v", err)
	}
	if string(got) != string(content) {
		t.Errorf("内容不对: %q", got)
	}
}

// 原子写入：内容正确，且不留临时文件。
func TestAtomicWriteBackup(t *testing.T) {
	dir := t.TempDir()
	target := filepath.Join(dir, "config.bak")
	data := []byte(`{"hello":"world"}`)

	if err := AtomicWriteBackup(target, data); err != nil {
		t.Fatalf("写入失败: %v", err)
	}
	got, err := os.ReadFile(target)
	if err != nil {
		t.Fatalf("读回失败: %v", err)
	}
	if string(got) != string(data) {
		t.Errorf("内容不对: %q", got)
	}
	// 不该残留临时文件
	entries, _ := os.ReadDir(dir)
	for _, e := range entries {
		if strings.HasPrefix(e.Name(), ".backup-") {
			t.Errorf("残留临时文件: %s", e.Name())
		}
	}
}

// 覆盖已有文件。
func TestAtomicWriteBackupOverwrite(t *testing.T) {
	dir := t.TempDir()
	target := filepath.Join(dir, "c.bak")
	if err := os.WriteFile(target, []byte("old"), 0o600); err != nil {
		t.Fatal(err)
	}
	if err := AtomicWriteBackup(target, []byte("new")); err != nil {
		t.Fatalf("覆盖失败: %v", err)
	}
	got, _ := os.ReadFile(target)
	if string(got) != "new" {
		t.Errorf("应为 new，实际 %q", got)
	}
}

// 空路径要报错。
func TestAtomicWriteBackupEmptyPath(t *testing.T) {
	if err := AtomicWriteBackup("", []byte("x")); err == nil {
		t.Error("空路径应报错")
	}
}

// 目录不存在时要报错，不 panic。
func TestAtomicWriteBackupMissingDir(t *testing.T) {
	if err := AtomicWriteBackup("/nonexistent-dir-xyz/a.bak", []byte("x")); err == nil {
		t.Error("目录不存在应报错")
	}
}

// 清零。
func TestZeroBytes(t *testing.T) {
	b := []byte{1, 2, 3, 4}
	ZeroBytes(b)
	for i, v := range b {
		if v != 0 {
			t.Errorf("位置 %d 应清零，实际 %d", i, v)
		}
	}
}
