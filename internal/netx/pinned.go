package netx

import (
	"context"
	"fmt"
	"net"
	"strings"
	"time"
)

const (
	// defaultPerIPTimeout 是尝试单个候选 IP 的超时。污染 IP 通常表现为握手无响应，
	// 必须快速放弃换下一个，否则一个坏 IP 就能把整个请求拖死在总超时上。
	defaultPerIPTimeout = 3 * time.Second
)

// PinnedDialer 对名单内的域名优先用「自证通过」的 IP 直连，其余地址交给默认 Dialer。
//
// 只替换 DialContext 的拨号目标：调用方（http.Transport）仍然按 URL 里的域名
// 生成 Host 头与 TLS ServerName，证书校验不受影响。名单内所有候选都连不上时，
// 退回系统默认拨号，宁可回到污染前的行为，也不把功能打死。
type PinnedDialer struct {
	base  *net.Dialer
	pool  *IPPool
	hosts map[string]struct{}

	// OnConnect 在拨号成功时回调，供上层打印「实际使用的 IP」；可为 nil。
	OnConnect func(host string, ip net.IP)

	// dialFn 仅供测试注入：记录 / 伪造拨号结果，生产环境为 nil，走 base.DialContext。
	dialFn func(ctx context.Context, network, address string) (net.Conn, error)
	// perIPTimeout 仅供测试缩短，零值用 defaultPerIPTimeout。
	perIPTimeout time.Duration
}

// NewPinnedDialer 构造拨号器。不传 hosts 时使用 TMDbHosts（api.themoviedb.org 等）。
func NewPinnedDialer(hosts ...string) *PinnedDialer {
	if len(hosts) == 0 {
		hosts = TMDbHosts
	}
	set := make(map[string]struct{}, len(hosts))
	for _, host := range hosts {
		if key := normalizeHost(host); key != "" {
			set[key] = struct{}{}
		}
	}
	return &PinnedDialer{
		base: &net.Dialer{
			Timeout:   30 * time.Second,
			KeepAlive: 30 * time.Second,
		},
		pool:  NewIPPool(NewDoHResolver()),
		hosts: set,
	}
}

// NewPinnedDialerWithPool 用指定候选池构造拨号器。
//
// 生产环境应传 netx.DefaultPool()：管理接口写入的名单 + 自动发现的 IP 都在
// 那个池里，只有共享实例才会「写完即生效」。
func NewPinnedDialerWithPool(pool *IPPool, hosts ...string) *PinnedDialer {
	d := NewPinnedDialer(hosts...)
	if pool != nil {
		d.pool = pool
	}
	return d
}

// DialContext 实现与 net.Dialer 相同的签名，可直接赋给 http.Transport.DialContext。
//
// 名单外地址或地址格式异常时原样透传；名单内地址先取自证通过的 IP（最近成功
// 的排最前），逐个尝试，每 IP 单独超时。全部失败时退回系统默认拨号。
func (d *PinnedDialer) DialContext(ctx context.Context, network, address string) (net.Conn, error) {
	host, port, err := net.SplitHostPort(address)
	if err != nil {
		// 没有端口的一律认为不是我们需要处理的形态，交给底层报原始错误。
		return d.dial(ctx, network, address)
	}
	key := normalizeHost(host)
	if _, ok := d.hosts[key]; !ok {
		return d.dial(ctx, network, address)
	}

	ips := d.pool.Verified(ctx, key)
	if len(ips) == 0 {
		// 候选全灭：退回系统默认解析，保持与改动前一致的可用性。
		return d.dial(ctx, network, address)
	}

	var lastErr error
	for _, ip := range ips {
		if !networkAllowsIP(network, ip) {
			continue
		}
		target := net.JoinHostPort(ip.String(), port)
		attemptCtx, cancel := context.WithTimeout(ctx, d.ipTimeout())
		conn, dialErr := d.dial(attemptCtx, network, target)
		cancel()
		if dialErr == nil {
			d.pool.MarkSuccess(key, ip)
			if d.OnConnect != nil {
				d.OnConnect(key, ip)
			}
			return conn, nil
		}
		// 拨不通立即冷却，下一次请求不再浪费时间在同一个坏 IP 上。
		d.pool.MarkFailure(key, ip)
		lastErr = dialErr
	}

	// 自证通过的 IP 全部拨号失败，仍然退回系统默认拨号做最后一搏。
	if conn, fallbackErr := d.dial(ctx, network, address); fallbackErr == nil {
		return conn, nil
	} else if lastErr == nil {
		lastErr = fallbackErr
	}
	return nil, fmt.Errorf("netx: 直连 %s 全部 IP 失败: %w", key, lastErr)
}

// dial 走注入的测试函数或真实 Dialer。
func (d *PinnedDialer) dial(ctx context.Context, network, address string) (net.Conn, error) {
	if d.dialFn != nil {
		return d.dialFn(ctx, network, address)
	}
	return d.base.DialContext(ctx, network, address)
}

// ipTimeout 返回单 IP 超时，测试可缩短。
func (d *PinnedDialer) ipTimeout() time.Duration {
	if d.perIPTimeout > 0 {
		return d.perIPTimeout
	}
	return defaultPerIPTimeout
}

// networkAllowsIP 过滤掉与 network 协议族不匹配的地址（tcp4 / tcp6）。
func networkAllowsIP(network string, ip net.IP) bool {
	switch {
	case strings.HasSuffix(network, "4"):
		return ip.To4() != nil
	case strings.HasSuffix(network, "6"):
		return ip.To4() == nil
	default:
		return true
	}
}
