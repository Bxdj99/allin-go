package prompt

// 这个文件锁的是「切换提示词模式不能丢正文」。
//
// 踩过的坑：从 inject 切到 scrub 时，请求体只带了 mode，
// 早年实现是整个替换 cfg.Prompt，于是 inline 被清空。
// scrub 不需要正文所以不报错，用户再切回 inject 就发现人设没了。
// 现在改成「只改传进来的字段，没传的保留原值」。
//
// 因为这段逻辑在 gateway 的 HTTP handler 里（不好单独测），
// 这里用一个等价的保留函数把语义钉住，handler 里调它。

import "testing"

func TestModeSwitchKeepsInline(t *testing.T) {
	// 当前：inject 带 1395 字正文；切到 scrub（不带正文）
	mode, inline, _ := MergeConfig(ModeInject, "人设正文", "", ModeScrub, "", "")
	if mode != ModeScrub {
		t.Errorf("mode 应改成 scrub，实际 %q", mode)
	}
	if inline != "人设正文" {
		t.Errorf("正文被清空了 —— 再切回 inject 就丢人设了，实际 %q", inline)
	}
}

func TestModeSwitchBackKeepsInline(t *testing.T) {
	// 再切回 inject（依然不带正文）
	mode, inline, _ := MergeConfig(ModeScrub, "人设正文", "", ModeInject, "", "")
	if mode != ModeInject {
		t.Errorf("mode 应变成 inject，实际 %q", mode)
	}
	if inline != "人设正文" {
		t.Errorf("正文必须还在，实际 %q", inline)
	}
}

func TestExplicitNewInlineOverrides(t *testing.T) {
	mode, inline, _ := MergeConfig(ModeInject, "旧正文", "", ModeInject, "新正文", "")
	if mode != ModeInject || inline != "新正文" {
		t.Errorf("显式传了新正文应覆盖，实际 mode=%q inline=%q", mode, inline)
	}
}

func TestFileFieldKeptToo(t *testing.T) {
	_, _, file := MergeConfig(ModeInject, "", "/tmp/p.txt", ModeScrub, "", "")
	if file != "/tmp/p.txt" {
		t.Errorf("文件路径也该保留，实际 %q", file)
	}
}
