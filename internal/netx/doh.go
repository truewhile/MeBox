// Package netx 提供绕过 DNS 污染的最小网络工具集。
//
// 场景：本机对 api.themoviedb.org 的解析被污染成 173.252.88.133（Facebook 的
// IP），TCP 直接不通，表现为 TMDb 抓取全部失败、首页空白。系统 hosts 不允许改，
// 也不想强制走代理。更麻烦的是国内 DoH 的答案同样会中毒（实测 aliyun 返回
// Twitter / Facebook 段、doh.pub 返回 Dropbox 段），所以不能直接采信 DoH。
//
// 本包的做法是「候选池 + 自证」：
//
//  1. 候选 = MEBOX_TMDB_IPS（人工钉死）> 内置静态表 > DoH 结果，合并去重；
//  2. 每个候选做 TCP 443 + TLS(SNI=原域名) + GET /3/configuration 自证，
//     200 / 401 才算真实可达；
//  3. HTTP Transport 只替换「拨号目标地址」，URL / Host 头 / TLS SNI 全部
//     保持原域名；把 URL 里的域名换成 IP 会让 CloudFront 直接 403。
//
// 关键边界：本包只影响 TCP 连接的对端 IP，不重写 URL，也不改系统 hosts。
package netx

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net"
	"net/http"
	"net/url"
	"os"
	"strings"
	"sync"
	"time"
)

const (
	// defaultDoHEndpoint 是默认的 DoH 服务地址（阿里 DNS，国内可直连）。
	defaultDoHEndpoint = "https://dns.alidns.com/resolve"
	// defaultDoHTimeout 是单次 DoH 查询的超时。
	defaultDoHTimeout = 3 * time.Second
	// defaultResolveTTL 是进程内解析结果的默认缓存时长。
	defaultResolveTTL = 10 * time.Minute
)

// cacheEntry 是一条带过期时间的解析结果。
type cacheEntry struct {
	ips     []net.IP
	expires time.Time
}

// resolveCall 是一次进行中的解析，用于并发去重（单飞）。
type resolveCall struct {
	done chan struct{}
	ips  []net.IP
	err  error
}

// Resolver 用 DoH 解析域名，带进程内缓存与并发去重。
//
// 零值不可用，必须用 NewDoHResolver 构造。所有字段读写在 mu 保护下，
// 可被多个 goroutine 共享。
type Resolver struct {
	mu       sync.Mutex
	client   *http.Client
	endpoint string
	ttl      time.Duration
	cache    map[string]cacheEntry
	inflight map[string]*resolveCall
	now      func() time.Time
}

// NewDoHResolver 构造默认 Resolver：阿里 DoH 端点、3s 超时、10 分钟缓存。
//
// DoH 本身也走 HTTPS，因此不能用被污染的域名，否则会自举失败；这里固定用
// dns.alidns.com，本机解析正常。可用 MEBOX_TMDB_DOH 换成其他 DoH 端点
// （值里带 :// 才视为端点，例如 https://doh.pub/dns-query）。
//
// 注意：国内 DoH 的答案同样可能中毒（实测 aliyun 返回 Twitter / Facebook 段
// 的假 IP），所以本函数的输出只作为候选，必须经 IPPool 自证后才能使用。
func NewDoHResolver() *Resolver {
	transport := &http.Transport{
		// 明确不走环境代理：DoH 的意义就是在「没有代理」时也能拿到候选 IP。
		Proxy:               nil,
		ForceAttemptHTTP2:   true,
		MaxIdleConns:        4,
		IdleConnTimeout:     90 * time.Second,
		TLSHandshakeTimeout: defaultDoHTimeout,
	}
	endpoint := defaultDoHEndpoint
	if override := strings.TrimSpace(os.Getenv("MEBOX_TMDB_DOH")); strings.Contains(override, "://") {
		endpoint = override
	}
	return &Resolver{
		client:   &http.Client{Timeout: defaultDoHTimeout, Transport: transport},
		endpoint: endpoint,
		ttl:      defaultResolveTTL,
		cache:    make(map[string]cacheEntry),
		inflight: make(map[string]*resolveCall),
		now:      time.Now,
	}
}

// dohResponse 是 DoH JSON 响应的最小子集（RFC 8484 的 JSON 兼容格式）。
type dohResponse struct {
	Status int `json:"Status"`
	Answer []struct {
		Type int    `json:"type"`
		Data string `json:"data"`
	} `json:"Answer"`
}

// Resolve 解析 host 的 A 记录，返回 IPv4 候选列表。
//
// 命中缓存直接返回；未命中时同一 host 只发一次 DoH 请求，其余调用等待结果。
// 返回值只当候选：国内 DoH 的上游同样会返回假 IP，调用方必须自证后再使用。
// 解析失败时返回错误，由 IPPool 决定是否用静态表继续。
func (r *Resolver) Resolve(ctx context.Context, host string) ([]net.IP, error) {
	key := normalizeHost(host)
	if key == "" {
		return nil, errors.New("netx: 解析主机为空")
	}

	r.mu.Lock()
	if entry, ok := r.cache[key]; ok && r.now().Before(entry.expires) {
		ips := cloneIPs(entry.ips)
		r.mu.Unlock()
		return ips, nil
	}
	if call, ok := r.inflight[key]; ok {
		r.mu.Unlock()
		select {
		case <-call.done:
			return cloneIPs(call.ips), call.err
		case <-ctx.Done():
			return nil, ctx.Err()
		}
	}
	call := &resolveCall{done: make(chan struct{})}
	r.inflight[key] = call
	r.mu.Unlock()

	ips, err := r.lookup(ctx, key)

	r.mu.Lock()
	if err == nil {
		r.cache[key] = cacheEntry{ips: cloneIPs(ips), expires: r.now().Add(r.ttl)}
	}
	call.ips, call.err = ips, err
	delete(r.inflight, key)
	r.mu.Unlock()
	close(call.done)

	return cloneIPs(ips), err
}

// lookup 真正发起一次 DoH 查询，不做缓存与单飞。
func (r *Resolver) lookup(ctx context.Context, host string) ([]net.IP, error) {
	endpoint, err := url.Parse(r.endpoint)
	if err != nil {
		return nil, fmt.Errorf("netx: DoH 端点非法 %q: %w", r.endpoint, err)
	}
	query := endpoint.Query()
	query.Set("name", host)
	query.Set("type", "A")
	endpoint.RawQuery = query.Encode()

	req, err := http.NewRequestWithContext(ctx, http.MethodGet, endpoint.String(), nil)
	if err != nil {
		return nil, fmt.Errorf("netx: 构造 DoH 请求失败: %w", err)
	}
	req.Header.Set("Accept", "application/dns-json")

	resp, err := r.client.Do(req)
	if err != nil {
		return nil, fmt.Errorf("netx: DoH 查询 %s 失败: %w", host, err)
	}
	defer resp.Body.Close()
	if resp.StatusCode != http.StatusOK {
		return nil, fmt.Errorf("netx: DoH 查询 %s 返回 %d", host, resp.StatusCode)
	}

	body, err := io.ReadAll(io.LimitReader(resp.Body, 1<<20))
	if err != nil {
		return nil, fmt.Errorf("netx: 读取 DoH 响应失败: %w", err)
	}
	var parsed dohResponse
	if err := json.Unmarshal(body, &parsed); err != nil {
		return nil, fmt.Errorf("netx: 解析 DoH 响应失败: %w", err)
	}
	if parsed.Status != 0 {
		return nil, fmt.Errorf("netx: DoH 查询 %s 状态码 %d", host, parsed.Status)
	}

	var ips []net.IP
	for _, answer := range parsed.Answer {
		// 只取 A 记录；type 5 是 CNAME，交给上游自己跟完就行。
		if answer.Type != 1 {
			continue
		}
		if ip := net.ParseIP(strings.TrimSpace(answer.Data)); ip != nil && ip.To4() != nil {
			ips = append(ips, ip)
		}
	}
	ips = dedupeIPs(ips)
	if len(ips) == 0 {
		return nil, fmt.Errorf("netx: DoH 查询 %s 没有 A 记录", host)
	}
	return ips, nil
}

// normalizeHost 统一主机名大小写并去掉结尾的点，保证缓存 key 一致。
func normalizeHost(host string) string {
	return strings.TrimSuffix(strings.ToLower(strings.TrimSpace(host)), ".")
}

// cloneIPs 复制 IP 切片，避免调用方改到缓存里的数据。
func cloneIPs(ips []net.IP) []net.IP {
	if len(ips) == 0 {
		return nil
	}
	out := make([]net.IP, len(ips))
	copy(out, ips)
	return out
}

// dedupeIPs 去重并保持首次出现的顺序。
func dedupeIPs(ips []net.IP) []net.IP {
	seen := make(map[string]struct{}, len(ips))
	out := ips[:0]
	for _, ip := range ips {
		key := ip.String()
		if _, ok := seen[key]; ok {
			continue
		}
		seen[key] = struct{}{}
		out = append(out, ip)
	}
	return out
}
