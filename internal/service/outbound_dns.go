package service

// 纯 Go 静态二进制（CGO_ENABLED=0，官方 Release 与 CI 产物都是）在 Linux 上由
// net 包自带的解析器读取 /etc/resolv.conf。Android/Termux、distroless、精简容器
// 等环境没有这个文件，解析器会退化到 127.0.0.1:53 / [::1]:53，于是所有外部域名
// 解析直接失败：
//
//	lookup xxx.cjjd19.com on [::1]:53: read udp [::1]:49202->[::1]:53: read: connection refused
//
// 表现是 STRM 元数据下载、视频流转发全部 failed，但 OpenList 账号测试却是 ok
// （账号写的是 127.0.0.1:5244 这种 IP 字面量，不需要解析），非常容易误判成网盘故障。
//
// 这里在「系统 resolv.conf 不可用」时给出可配置的兜底解析器；系统配置正常时
// 返回 nil，行为与官方二进制完全一致，不改变任何既有环境。
//
// 可用 MEBOX_DNS 覆盖兜底服务器，例如：
//
//	MEBOX_DNS=192.168.1.1      # 自动补 :53
//	MEBOX_DNS=192.168.1.1:5353 # 自定义端口

import (
	"context"
	"net"
	"net/http"
	"os"
	"strings"
	"time"
)

const (
	// systemResolvConf 是 Linux 上 glibc / Go 解析器共同约定的配置路径。
	systemResolvConf = "/etc/resolv.conf"
	// defaultOutboundDNS 是系统没有可用 nameserver 时的兜底 DNS。
	defaultOutboundDNS = "223.5.5.5:53"
)

// outboundDNSServer 返回兜底 DNS 服务器地址（含端口）。
func outboundDNSServer() string {
	v := strings.TrimSpace(os.Getenv("MEBOX_DNS"))
	if v == "" {
		return defaultOutboundDNS
	}
	if _, _, err := net.SplitHostPort(v); err == nil {
		return v
	}
	return net.JoinHostPort(v, "53")
}

// resolvConfUsable 判断 resolv.conf 是否给出至少一个 nameserver。
// 文件不存在、读不出来、或只有注释/空行，都视为不可用。
func resolvConfUsable(path string) bool {
	data, err := os.ReadFile(path) // #nosec G304 -- path 由调用方固定传入系统路径或测试临时文件
	if err != nil {
		return false
	}
	for _, line := range strings.Split(string(data), "\n") {
		line = strings.TrimSpace(line)
		if line == "" || strings.HasPrefix(line, "#") || strings.HasPrefix(line, ";") {
			continue
		}
		fields := strings.Fields(line)
		if len(fields) >= 2 && fields[0] == "nameserver" {
			return true
		}
	}
	return false
}

// outboundResolver 返回兜底解析器；系统配置可用时返回 nil（沿用默认解析器）。
func outboundResolver(path string) *net.Resolver {
	if resolvConfUsable(path) {
		return nil
	}
	server := outboundDNSServer()
	return &net.Resolver{
		PreferGo: true,
		Dial: func(ctx context.Context, network, _ string) (net.Conn, error) {
			d := &net.Dialer{Timeout: 5 * time.Second}
			return d.DialContext(ctx, "udp", server)
		},
	}
}

// outboundDialer 返回带兜底解析器的 Dialer；系统配置可用时等价于默认 Dialer。
func outboundDialer(path string) *net.Dialer {
	d := &net.Dialer{Timeout: 30 * time.Second, KeepAlive: 30 * time.Second}
	if r := outboundResolver(path); r != nil {
		d.Resolver = r
	}
	return d
}

// outboundTransport 返回供外网请求（STRM 元数据下载等）使用的 Transport。
// 其余参数保持 http.DefaultTransport 语义，避免代理/HTTP2 行为变化。
func outboundTransport() *http.Transport {
	dialer := outboundDialer(systemResolvConf)
	return &http.Transport{
		Proxy:                 http.ProxyFromEnvironment,
		DialContext:           dialer.DialContext,
		TLSClientConfig:       outboundTLSConfig(),
		ForceAttemptHTTP2:     true,
		MaxIdleConns:          100,
		IdleConnTimeout:       90 * time.Second,
		TLSHandshakeTimeout:   10 * time.Second,
		ExpectContinueTimeout: 1 * time.Second,
	}
}
