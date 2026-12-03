package config

import (
	"os"
	"path/filepath"
	"testing"
)

// 核心回归：保存时必须同步写「中转文件」。
//
// 注意不能直接断言 mirror 路径被写：网关以 uid 2000 运行，
// 而模块目录的 SELinux 上下文是 system_file，连新建文件都会被拒。
// 所以真正的落盘动作是「写 /data/local/tmp 下的中转文件，
// 由 guard.sh / service.sh 以 root 搬进模块目录」。
// 这里验证的是中转文件被写出且内容与主配置一致。
func TestSaveWritesMirror(t *testing.T) {
	dir := t.TempDir()
	// 关键：把中转路径指到临时目录，绝不能写真实路径 ——
	// 否则 guard.sh 会把测试数据当成面板配置搬进权威盘。
	SetConfigStagingPathForTest(filepath.Join(dir, "staging.json"))
	defer SetConfigStagingPathForTest("")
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

	staging, err := os.ReadFile(stagingPath())
	if err != nil {
		t.Fatalf("中转文件没写成（%s）: %v", stagingPath(), err)
	}
	if len(staging) == 0 {
		t.Fatal("中转文件为空")
	}
	if string(runRaw) != string(staging) {
		t.Fatal("中转文件与主配置内容不一致 —— 权威盘会落后")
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

// 中转文件路径是固定的（/data/local/tmp 下），与 mirror 入参无关。
func TestMirrorStagingPathFixed(t *testing.T) {
	// 默认（未 override）时指向固定路径
	SetConfigStagingPathForTest("")
	if got := mirrorStagingPath("/whatever/path.json"); got != ConfigStagingPath {
		t.Errorf("中转路径应固定为 %s，实际 %s", ConfigStagingPath, got)
	}
	if !filepath.IsAbs(ConfigStagingPath) {
		t.Error("中转路径必须是绝对路径")
	}
	// override 后应生效（测试隔离机制本身也要验）
	custom := filepath.Join(t.TempDir(), "x.json")
	SetConfigStagingPathForTest(custom)
	defer SetConfigStagingPathForTest("")
	if got := mirrorStagingPath("/whatever/path.json"); got != custom {
		t.Errorf("override 后应为 %s，实际 %s", custom, got)
	}
}

// 多次保存后中转文件始终跟主配置一致（防止第二次漏写）。
func TestMirrorStaysInSyncAcrossSaves(t *testing.T) {
	dir := t.TempDir()
	SetConfigStagingPathForTest(filepath.Join(dir, "staging.json"))
	defer SetConfigStagingPathForTest("")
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
		runRaw, _ := os.ReadFile(runPath)
		staging, err := os.ReadFile(stagingPath())
		if err != nil {
			t.Fatalf("第 %d 次保存后中转文件读不到: %v", i, err)
		}
		if string(runRaw) != string(staging) {
			t.Fatalf("第 %d 次保存后两份不一致", i)
		}
	}
}
