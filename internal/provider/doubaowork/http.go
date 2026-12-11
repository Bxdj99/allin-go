package doubaowork

import (
	"crypto/tls"
	"crypto/x509"
	"net"
	"net/http"
	"time"
)

// HTTPClient 是豆包所有请求共用的客户端。
//
// 2026-12-10 修：这里曾经用 InsecureSkipVerify 绕过代理节点的证书错配。
// 豆包请求携带 Cookie 凭据，不能对中间人敞开；现在恢复严格校验，
// 证书或主机名不匹配就拒绝。根证书由 provider 包注入内置 CA 池
// （Android 静态二进制找不到系统根证书）。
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
		TLSClientConfig:     &tls.Config{MinVersion: tls.VersionTLS12},
	},
}

// SetRootCAs 给豆包客户端挂上根证书池（由 provider 包在 init 调用）。
func SetRootCAs(pool *x509.CertPool) {
	if pool == nil {
		return
	}
	if tr, ok := HTTPClient.Transport.(*http.Transport); ok {
		if tr.TLSClientConfig == nil {
			tr.TLSClientConfig = &tls.Config{MinVersion: tls.VersionTLS12}
		}
		tr.TLSClientConfig.RootCAs = pool
	}
}
