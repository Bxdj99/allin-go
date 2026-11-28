package prompt

// MergeConfig 合并一次提示词配置更新：只覆盖传进来的非空字段。
//
// 为什么需要：切换模式时客户端常常只发 mode。早年实现是整个替换
// cfg.Prompt，于是从 inject 切到 scrub（scrub 不需要正文）时 inline
// 被清空 —— 再切回来人设就没了，而且不报错，发请求才发现变成裸模型。
func MergeConfig(curMode, curInline, curFile, newMode, newInline, newFile string) (mode, inline, file string) {
	mode = newMode
	if mode == "" {
		mode = curMode
	}
	inline = newInline
	if inline == "" {
		inline = curInline
	}
	file = newFile
	if file == "" {
		file = curFile
	}
	return mode, inline, file
}
