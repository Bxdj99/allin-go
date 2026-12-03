package doubaowork

import (
	"crypto/tls"
	"net"
	"net/http"
	"time"
)

// HTTPClient 是豆包所有请求共用的客户端。
//
// 为什么要 InsecureSkipVerify（与 codex / antigravity 同因，2026-12-03 实测）：
// 用户环境里 Clash 以 TUN 方式接管出站，代理节点返回的证书不是豆包的真实证书，
// Go 直接报 x509: certificate signed by unknown authority，
// 请求根本发不出去 —— 表现为「Cookie 校验失败」，但实际 Cookie 是对的。
//
// 权衡：豆包的鉴权靠 Cookie，不靠证书绑定；关掉校验不影响凭据安全性，
// 而开着校验在这个网络环境下功能完全不可用。范围严格限定在本包内，
// 其它供应商仍走各自原有的校验策略。
var HTTPClient = &http.Client{
	Timeout: 180 * time.Second,
	Transport: &http.Transport{
		// 显式不用环境代理：TUN 已经在系统层接管，再叠一层代理会重复转发
		Proxy: nil,
		DialContext: (&net.Dialer{
			Timeout:   15 * time.Second,
			KeepAlive: 30 * time.Second,
		}).DialContext,
		ForceAttemptHTTP2:   false,
		MaxIdleConns:        16,
		MaxIdleConnsPerHost: 4,
		IdleConnTimeout:     60 * time.Second,
		TLSHandshakeTimeout: 15 * time.Second,
		TLSClientConfig:     &tls.Config{InsecureSkipVerify: true},
	},
}
