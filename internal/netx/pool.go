package netx

// 国内 DoH 的答案本身也会中毒：aliyun 会返回 Twitter / Facebook 段的假 IP，
// doh.pub 会返回 Dropbox 段的假 IP，1.1.1.1 / dns.google 直连超时。因此
// DoH 结果只能当「候选」，不能当结论。本文件实现候选池 + 自证：
//
//  1. 候选按优先级合并去重：MEBOX_TMDB_IPS（运维手动钉）> 落库名单（自动发现
//     或管理接口手动选取）> 内置静态表 > DoH；
//  2. 每个候选做一次 TCP 443 + TLS(SNI=原域名) + GET /3/configuration 自证，
//     200 或 401 才算真实可达（无 key 时 401 也证明打到了真服务器）；
//  3. 通过自证的 IP 缓存 30 分钟并按最近成功排序，拨号失败即冷却 10 分钟；
//  4. 全部候选失败时由拨号器退回系统默认解析，不让 TMDb 功能整体死掉。

import (
	"context"
	"errors"
	"fmt"
	"io"
	"net"
	"net/http"
	"os"
	"sort"
	"strings"
	"sync"
	"time"
)

const (
	// verifiedTTL 是自证通过的 IP 的缓存时长。
	verifiedTTL = 30 * time.Minute
	// cooldownTTL 是拨号 / 自证失败的 IP 的冷却时长。
	cooldownTTL = 10 * time.Minute
	// probeTimeout 是单个 IP 自证的总超时。
	probeTimeout = 3 * time.Second
	// probeConcurrency 限制同时自证的 IP 数，避免冷启动时一次打出几十个连接。
	// 设为 8 是为了让常见候选数量（≤8）一轮探完，首个请求不至于等两轮超时。
	probeConcurrency = 8
	// probePath 是自证请求路径：TMDb API 的 configuration 端点，无 key 返回 401。
	probePath = "/3/configuration"
)

// verifiedIP 是一条通过自证的记录。
type verifiedIP struct {
	ip          net.IP
	lastSuccess time.Time
	until       time.Time
	order       int
}

// IPPool 维护每个域名的候选 IP、自证结果与冷却状态。
type IPPool struct {
	resolver *Resolver
	// probe 可被测试替换，生产环境用 probeTMDb。
	probe func(ctx context.Context, host string, ip net.IP) error

	// applied 是落库生效的候选名单（settings netx.tmdb_ips）：由自动发现或
	// 管理接口写入，优先级低于 MEBOX_TMDB_IPS、高于内置静态表。
	applied []net.IP
	// rangesURL / fetchRanges 是网段清单的注入点，只给测试与内网镜像用；
	// 为空时按 MEBOX_TMDB_RANGES_URL、再按 AWS 官方地址。
	rangesURL   string
	fetchRanges func(ctx context.Context, url string) ([]byte, error)

	mu       sync.Mutex
	verified map[string][]verifiedIP
	cooldown map[string]map[string]time.Time
	now      func() time.Time
}

// NewIPPool 构造候选池；resolver 为 nil 时使用默认 DoH 解析器。
func NewIPPool(resolver *Resolver) *IPPool {
	if resolver == nil {
		resolver = NewDoHResolver()
	}
	return &IPPool{
		resolver: resolver,
		probe:    probeTMDb,
		verified: make(map[string][]verifiedIP),
		cooldown: make(map[string]map[string]time.Time),
		now:      time.Now,
	}
}

// defaultPool 是进程级共享候选池。
//
// 拨号器与服务层（管理接口 / 自动发现）必须共用同一个实例：名单写在池的
// 内存里，各建一个池的话 SetApplied 只改到自己那份，拨号器完全看不到。
var defaultPool = NewIPPool(NewDoHResolver())

// DefaultPool 返回进程级共享候选池。
func DefaultPool() *IPPool { return defaultPool }

// StaticCandidateCount 返回内置静态表里的候选 IP 总数（管理接口展示用）。
func StaticCandidateCount() int {
	total := 0
	for _, host := range TMDbHosts {
		total += len(staticTMDbIPs[host])
	}
	return total
}

// Candidates 合并候选来源并去重：环境变量 > 落库名单 > 内置静态表 > DoH。
//
// DoH 失败不影响其他来源；静态表是主兜底，环境变量供运维手动钉死，
// 落库名单（自动发现 / 管理接口选取）放在中间，既比静态表新鲜，又不会
// 覆盖运维在环境变量里钉死的地址。
func (p *IPPool) Candidates(ctx context.Context, host string) []net.IP {
	host = normalizeHost(host)
	var out []net.IP
	out = append(out, envTMDbIPs()...)
	out = append(out, p.appliedIPs()...)
	out = append(out, cloneIPs(staticTMDbIPs[host])...)
	if ips, err := p.resolver.Resolve(ctx, host); err == nil {
		out = append(out, ips...)
	}
	return dedupeIPs(out)
}

// SetApplied 替换落库名单，并立刻让自证缓存与冷却状态失效。
//
// 管理接口写入或清空名单后必须调用它：拨号器下一次请求就会按新名单自证，
// 而不是等 30 分钟的缓存自然过期。
func (p *IPPool) SetApplied(ips []string) {
	parsed := parseIPList(ips)

	p.mu.Lock()
	p.applied = parsed
	p.verified = make(map[string][]verifiedIP)
	p.cooldown = make(map[string]map[string]time.Time)
	p.mu.Unlock()
}

// Applied 返回当前落库名单的字符串形式（状态展示 / 调试用）。
func (p *IPPool) Applied() []string {
	p.mu.Lock()
	defer p.mu.Unlock()
	out := make([]string, 0, len(p.applied))
	for _, ip := range p.applied {
		out = append(out, ip.String())
	}
	return out
}

// appliedIPs 复制一份落库名单，避免调用方改到池内数据。
func (p *IPPool) appliedIPs() []net.IP {
	p.mu.Lock()
	defer p.mu.Unlock()
	return cloneIPs(p.applied)
}

// Probe 对单个 IP 做一次自证（TCP443 + TLS(SNI=host) + GET /3/configuration）。
//
// 管理接口用它验证手工选取的地址：只有真打得到 TMDb 的 IP 才允许落库。
func (p *IPPool) Probe(ctx context.Context, host string, ip net.IP) error {
	if ip == nil || ip.To4() == nil {
		return errors.New("netx: 待自证的地址不是 IPv4")
	}
	probeCtx, cancel := context.WithTimeout(ctx, probeTimeout)
	defer cancel()
	return p.probe(probeCtx, normalizeHost(host), ip.To4())
}

// Verified 返回该域名当前可用（自证通过且不在冷却期）的 IP，按最近成功排序。
//
// 缓存为空或全部过期时触发一轮自证；自证失败的候选直接进入冷却期，
// 因此「全部候选都坏」的域名不会每次请求都重新打一遍。
func (p *IPPool) Verified(ctx context.Context, host string) []net.IP {
	host = normalizeHost(host)
	now := p.now()

	p.mu.Lock()
	var ready []verifiedIP
	for _, entry := range p.verified[host] {
		if entry.until.After(now) && !p.coolingLocked(host, entry.ip, now) {
			ready = append(ready, entry)
		}
	}
	p.mu.Unlock()
	if len(ready) > 0 {
		return sortedIPs(ready)
	}

	candidates := p.Candidates(ctx, host)
	p.mu.Lock()
	filtered := candidates[:0]
	for _, ip := range candidates {
		if !p.coolingLocked(host, ip, now) {
			filtered = append(filtered, ip)
		}
	}
	p.mu.Unlock()
	if len(filtered) == 0 {
		return nil
	}

	results := make([]verifiedIP, 0, len(filtered))
	var mu sync.Mutex
	var wg sync.WaitGroup
	sem := make(chan struct{}, probeConcurrency)
	// 同一轮自证共用一个时间戳：新通过的 IP 之间应按候选优先级排序，
	// 而不是按「谁先探测完」排序。
	verifyAt := p.now()
	for i, ip := range filtered {
		ip, idx := ip, i
		wg.Add(1)
		go func() {
			defer wg.Done()
			sem <- struct{}{}
			defer func() { <-sem }()

			probeCtx, cancel := context.WithTimeout(ctx, probeTimeout)
			defer cancel()
			if err := p.probe(probeCtx, host, ip); err != nil {
				p.MarkFailure(host, ip)
				return
			}
			mu.Lock()
			results = append(results, verifiedIP{
				ip:          ip,
				lastSuccess: verifyAt,
				until:       verifyAt.Add(verifiedTTL),
				order:       idx,
			})
			mu.Unlock()
		}()
	}
	wg.Wait()
	if len(results) == 0 {
		return nil
	}
	sort.SliceStable(results, func(i, j int) bool { return results[i].order < results[j].order })

	p.mu.Lock()
	p.verified[host] = results
	p.mu.Unlock()
	return sortedIPs(results)
}

// MarkSuccess 记录一次拨号成功：刷新缓存时长并更新「最近成功」时间。
func (p *IPPool) MarkSuccess(host string, ip net.IP) {
	host = normalizeHost(host)
	now := p.now()

	p.mu.Lock()
	defer p.mu.Unlock()
	entries := p.verified[host]
	for i := range entries {
		if entries[i].ip.Equal(ip) {
			entries[i].lastSuccess = now
			entries[i].until = now.Add(verifiedTTL)
			p.verified[host] = entries
			// 拨通了就解除冷却，否则成功的 IP 仍会被冷却期过滤掉。
			delete(p.cooldown[host], ip.String())
			return
		}
	}
	p.verified[host] = append(entries, verifiedIP{
		ip:          ip,
		lastSuccess: now,
		until:       now.Add(verifiedTTL),
		order:       len(entries),
	})
	delete(p.cooldown[host], ip.String())
}

// MarkFailure 把 IP 放进冷却期，并从自证缓存里作废。
func (p *IPPool) MarkFailure(host string, ip net.IP) {
	host = normalizeHost(host)
	now := p.now()

	p.mu.Lock()
	defer p.mu.Unlock()
	if p.cooldown[host] == nil {
		p.cooldown[host] = make(map[string]time.Time)
	}
	p.cooldown[host][ip.String()] = now.Add(cooldownTTL)
	entries := p.verified[host]
	for i := range entries {
		if entries[i].ip.Equal(ip) {
			entries[i].until = now
		}
	}
}

// coolingLocked 判断 IP 是否在冷却期；调用方必须持有 p.mu。
func (p *IPPool) coolingLocked(host string, ip net.IP, now time.Time) bool {
	until, ok := p.cooldown[host][ip.String()]
	return ok && until.After(now)
}

// sortedIPs 按最近成功时间倒序输出 IP；同一轮自证通过的按候选优先级。
func sortedIPs(entries []verifiedIP) []net.IP {
	sort.SliceStable(entries, func(i, j int) bool {
		if entries[i].lastSuccess.Equal(entries[j].lastSuccess) {
			return entries[i].order < entries[j].order
		}
		return entries[i].lastSuccess.After(entries[j].lastSuccess)
	})
	out := make([]net.IP, 0, len(entries))
	for _, entry := range entries {
		out = append(out, entry.ip)
	}
	return out
}

// envTMDbIPs 解析 MEBOX_TMDB_IPS（逗号分隔），非法项直接跳过。
func envTMDbIPs() []net.IP {
	raw := strings.TrimSpace(os.Getenv("MEBOX_TMDB_IPS"))
	if raw == "" {
		return nil
	}
	return parseIPList(strings.Split(raw, ","))
}

// parseIPList 把字符串列表转成去重后的 IPv4 候选；非法项跳过，
// 允许带 [] 包裹（部分编排环境会把值写成 JSON 数组样式）。
func parseIPList(values []string) []net.IP {
	var out []net.IP
	for _, raw := range values {
		part := strings.Trim(strings.TrimSpace(raw), "[]")
		if ip := net.ParseIP(part); ip != nil && ip.To4() != nil {
			out = append(out, ip.To4())
		}
	}
	return dedupeIPs(out)
}

// probeTMDb 对单个候选 IP 做自证：TCP 443 + TLS(SNI=host) + GET /3/configuration。
//
// URL 里写域名而不是 IP，标准库会自动用域名做 SNI 与证书校验；只有拨号目标
// 换成候选 IP。200 或 401 都算通过——401 说明已经打到真正的 TMDb 服务器。
func probeTMDb(ctx context.Context, host string, ip net.IP) error {
	target := net.JoinHostPort(ip.String(), "443")
	dialer := &net.Dialer{Timeout: probeTimeout}
	transport := &http.Transport{
		Proxy: nil,
		DialContext: func(ctx context.Context, network, _ string) (net.Conn, error) {
			return dialer.DialContext(ctx, "tcp", target)
		},
		TLSHandshakeTimeout: probeTimeout,
		DisableKeepAlives:   true,
	}
	defer transport.CloseIdleConnections()

	client := &http.Client{Timeout: probeTimeout, Transport: transport}
	req, err := http.NewRequestWithContext(ctx, http.MethodGet, "https://"+host+probePath, nil)
	if err != nil {
		return fmt.Errorf("netx: 构造自证请求失败: %w", err)
	}
	resp, err := client.Do(req)
	if err != nil {
		return fmt.Errorf("netx: 自证 %s 失败: %w", ip, err)
	}
	defer resp.Body.Close()
	_, _ = io.Copy(io.Discard, io.LimitReader(resp.Body, 8<<10))
	if resp.StatusCode == http.StatusOK || resp.StatusCode == http.StatusUnauthorized {
		return nil
	}
	return fmt.Errorf("netx: 自证 %s 返回 %d", ip, resp.StatusCode)
}
