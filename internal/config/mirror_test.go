package config

import (
	"os"
	"path/filepath"
	"testing"
)

// 核心回归：保存时必须同步写影子路径，两份内容一致。
func TestSaveWritesMirror(t *testing.T) {
	dir := t.TempDir()
	runPath := filepath.Join(dir, "run", "config.json")
	modPath := filepath.Join(dir, "mod", "config.json")

	st, err := NewStoreWithMirror(runPath, modPath)
	if err != nil {
		t.Fatalf("建 store 失败: %v", err)
	}
	cfg := st.Snapshot()
	cfg.Providers = append(cfg.Providers, &Provider{
		ID:     "trae-cn",
		Kind:   "trae",
		Models: []string{"m1", "m2", "m3"},
	})
	if err := st.Save(cfg); err != nil {
		t.Fatalf("保存失败: %v", err)
	}

	runRaw, err := os.ReadFile(runPath)
	if err != nil {
		t.Fatalf("运行目录没写成: %v", err)
	}
	modRaw, err := os.ReadFile(modPath)
	if err != nil {
		t.Fatalf("影子路径没写成: %v", err)
	}
	if string(runRaw) != string(modRaw) {
		t.Fatal("两份内容不一致 —— 重启会回退")
	}
	if len(modRaw) == 0 {
		t.Fatal("影子文件为空")
	}
}

// 影子路径为空时行为不变（不报错、不多写文件）。
func TestSaveWithoutMirror(t *testing.T) {
	dir := t.TempDir()
	runPath := filepath.Join(dir, "config.json")
	st, err := NewStore(runPath)
	if err != nil {
		t.Fatal(err)
	}
	cfg := st.Snapshot()
	cfg.Providers = append(cfg.Providers, &Provider{ID: "x"})
	if err := st.Save(cfg); err != nil {
		t.Fatalf("保存失败: %v", err)
	}
	if _, err := os.Stat(runPath); err != nil {
		t.Fatalf("主配置没写成: %v", err)
	}
}

// 影子路径与主路径相同时不重复写（避免同一文件写两次）。
func TestSaveMirrorSamePath(t *testing.T) {
	dir := t.TempDir()
	p := filepath.Join(dir, "config.json")
	st, err := NewStoreWithMirror(p, p)
	if err != nil {
		t.Fatal(err)
	}
	cfg := st.Snapshot()
	cfg.Providers = append(cfg.Providers, &Provider{ID: "y"})
	if err := st.Save(cfg); err != nil {
		t.Fatalf("保存失败: %v", err)
	}
	if _, err := os.Stat(p); err != nil {
		t.Fatalf("配置没写成: %v", err)
	}
}

// 影子目录不存在时要能自动建出来。
func TestMirrorCreatesParentDir(t *testing.T) {
	dir := t.TempDir()
	runPath := filepath.Join(dir, "a", "config.json")
	modPath := filepath.Join(dir, "b", "c", "d", "config.json")

	st, err := NewStoreWithMirror(runPath, modPath)
	if err != nil {
		t.Fatal(err)
	}
	cfg := st.Snapshot()
	if err := st.Save(cfg); err != nil {
		t.Fatalf("保存失败: %v", err)
	}
	if _, err := os.Stat(modPath); err != nil {
		t.Fatalf("影子路径的父目录没建出来: %v", err)
	}
}

// 多次保存后两份仍一致（防止第二次只写了一份）。
func TestMirrorStaysInSyncAcrossSaves(t *testing.T) {
	dir := t.TempDir()
	runPath := filepath.Join(dir, "run.json")
	modPath := filepath.Join(dir, "mod.json")
	st, err := NewStoreWithMirror(runPath, modPath)
	if err != nil {
		t.Fatal(err)
	}
	for i := 0; i < 3; i++ {
		cfg := st.Snapshot()
		cfg.Providers = append(cfg.Providers, &Provider{ID: "p" + string(rune('a'+i))})
		if err := st.Save(cfg); err != nil {
			t.Fatalf("第 %d 次保存失败: %v", i, err)
		}
	}
	runRaw, _ := os.ReadFile(runPath)
	modRaw, _ := os.ReadFile(modPath)
	if string(runRaw) != string(modRaw) {
		t.Fatal("多次保存后两份不一致")
	}
}
