package netx

// CloudFront 的边缘 IP 是可换的：TMDb 挂在 CloudFront 上，按 Host / SNI 路由，
// 只要网络可达，任意一个边缘地址都能服务 api.themoviedb.org。国内 DoH 给的答案
// 反而常是污染值，所以这里换个方向——直接从 AWS 官方的 ip-ranges.json 取
// CLOUDFRONT 的 IPv4 段，抽样后逐个自证，把真能用的挑出来。
//
// 流程：
//  1. 拉网段清单（MEBOX_TMDB_RANGES_URL 可换成镜像，默认 AWS 官方地址）；
//  2. 只留 prefixes[].service == "CLOUDFRONT" 且是 IPv4 的前缀；
//  3. 每个前缀最多抽 2 个地址（首 / 中 / 末 按前缀序号轮转），总数受 sample 限制；
//  4. 并发 8 路自证（单 IP 3s，口径与 IPPool 一致：TCP443 + TLS(SNI) + GET /3/configuration）；
//  5. 只返回通过者，按延迟升序——上层拿来落库，拨号器优先用最快的。
//
// 拉取失败必须向上报错：静默返回空名单会让上层误以为「扫了但都不通」，
// 于是一次网络抖动就被当成「没有可用 IP」写进库。

import (
	"context"
	"encoding/binary"
	"encoding/json"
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
	// defaultRangesURL 是 AWS 官方 IP 段清单（约 2.7MB）。
	defaultRangesURL = "https://ip-ranges.amazonaws.com/ip-ranges.json"
	// rangesTimeout 是拉取网段清单的总超时。
	rangesTimeout = 15 * time.Second
	// rangesMaxBytes 限制响应体大小，异常端点不至于把内存吃光。
	rangesMaxBytes = 16 << 20
	// discoverSampleDefault 是未指定 sample 时的抽样数量。
	discoverSampleDefault = 20
	// discoverSampleMax 是抽样数量上限：一轮 60 个已经能在 3s 超时内探完。
	discoverSampleMax = 60
	// discoverMaxPerPrefix 是每个前缀最多抽几个地址。
	discoverMaxPerPrefix = 2
)

// VerifiedIP 是一条通过自证的候选：IP 与本次自证耗时。
type VerifiedIP struct {
	IP      string        `json:"ip"`
	Latency time.Duration `json:"-"`
}

// MarshalJSON 把延迟换成毫秒：管理接口不该看到纳秒，前端也只关心毫秒。
func (v VerifiedIP) MarshalJSON() ([]byte, error) {
	return json.Marshal(struct {
		IP        string `json:"ip"`
		LatencyMS int64  `json:"latency_ms"`
	}{IP: v.IP, LatencyMS: v.Latency.Milliseconds()})
}

// Hooks 是自证与网段拉取的注入点，只给测试用；生产环境保持零值。
type Hooks struct {
	Probe       func(ctx context.Context, host string, ip net.IP) error
	FetchRanges func(ctx context.Context, url string) ([]byte, error)
	RangesURL   string
}

// SetHooks 替换自证 / 网段拉取实现（测试专用）。
//
// 放在这里是为了让 service 层的单测能注入 httptest 的假网段和假探针，
// 不必真的打 AWS 或 TMDb。
func (p *IPPool) SetHooks(h Hooks) {
	p.mu.Lock()
	defer p.mu.Unlock()
	if h.Probe != nil {
		p.probe = h.Probe
	}
	if h.FetchRanges != nil {
		p.fetchRanges = h.FetchRanges
	}
	if url := strings.TrimSpace(h.RangesURL); url != "" {
		p.rangesURL = url
	}
}

// Discover 拉取 CloudFront 网段、抽样自证，返回可用 IP（按延迟升序）。
//
// sample <= 0 用默认 20，超过 60 按 60 处理。ranges 拉取失败返回错误，
// 由上层决定回退到已有名单 / 静态表，而不是把空结果当成结论。
func (p *IPPool) Discover(ctx context.Context, sample int) ([]VerifiedIP, error) {
	limit := normalizeDiscoverSample(sample)
	endpoint := p.rangesEndpoint()

	body, err := p.loadRanges(ctx, endpoint)
	if err != nil {
		return nil, fmt.Errorf("netx: 拉取 CloudFront 网段失败: %w", err)
	}
	prefixes, err := parseCloudFrontIPv4(body)
	if err != nil {
		return nil, err
	}
	if len(prefixes) == 0 {
		return nil, fmt.Errorf("netx: %s 里没有 CLOUDFRONT 的 IPv4 前缀", endpoint)
	}
	targets := samplePrefixAddresses(prefixes, limit)
	if len(targets) == 0 {
		return nil, fmt.Errorf("netx: 从 %d 个 CLOUDFRONT 前缀里没有抽到可用地址", len(prefixes))
	}
	return p.probeCandidates(ctx, TMDbHosts[0], targets), nil
}

// normalizeDiscoverSample 把 sample 收进 [默认值, 上限] 区间。
func normalizeDiscoverSample(sample int) int {
	if sample <= 0 {
		return discoverSampleDefault
	}
	if sample > discoverSampleMax {
		return discoverSampleMax
	}
	return sample
}

// rangesEndpoint 决定网段清单地址：注入值 > MEBOX_TMDB_RANGES_URL > AWS 官方。
func (p *IPPool) rangesEndpoint() string {
	p.mu.Lock()
	injected := strings.TrimSpace(p.rangesURL)
	p.mu.Unlock()
	if injected != "" {
		return injected
	}
	if env := strings.TrimSpace(os.Getenv("MEBOX_TMDB_RANGES_URL")); env != "" {
		return env
	}
	return defaultRangesURL
}

// loadRanges 读取网段清单原文：有注入的 fetch 就用注入的，否则走 HTTP。
func (p *IPPool) loadRanges(ctx context.Context, url string) ([]byte, error) {
	p.mu.Lock()
	fetch := p.fetchRanges
	p.mu.Unlock()
	if fetch != nil {
		return fetch(ctx, url)
	}

	client := &http.Client{Timeout: rangesTimeout}
	req, err := http.NewRequestWithContext(ctx, http.MethodGet, url, nil)
	if err != nil {
		return nil, fmt.Errorf("netx: 构造网段请求失败: %w", err)
	}
	resp, err := client.Do(req)
	if err != nil {
		return nil, fmt.Errorf("netx: 请求 %s 失败: %w", url, err)
	}
	defer resp.Body.Close()
	if resp.StatusCode != http.StatusOK {
		return nil, fmt.Errorf("netx: %s 返回 %d", url, resp.StatusCode)
	}
	body, err := io.ReadAll(io.LimitReader(resp.Body, rangesMaxBytes))
	if err != nil {
		return nil, fmt.Errorf("netx: 读取 %s 响应失败: %w", url, err)
	}
	return body, nil
}

// awsRangesPayload 是 ip-ranges.json 的最小可用子集。
type awsRangesPayload struct {
	Prefixes []struct {
		IPPrefix string `json:"ip_prefix"`
		Service  string `json:"service"`
	} `json:"prefixes"`
}

// parseCloudFrontIPv4 过滤出 service=CLOUDFRONT 的 IPv4 前缀。
//
// 单个前缀格式非法时跳过而不是整体失败：AWS 偶尔会加新字段 / 新格式，
// 不能因为一条脏数据就让整个发现流程停摆。
func parseCloudFrontIPv4(body []byte) ([]*net.IPNet, error) {
	var payload awsRangesPayload
	if err := json.Unmarshal(body, &payload); err != nil {
		return nil, fmt.Errorf("netx: 解析网段清单失败: %w", err)
	}
	out := make([]*net.IPNet, 0, len(payload.Prefixes))
	for _, prefix := range payload.Prefixes {
		if !strings.EqualFold(strings.TrimSpace(prefix.Service), "CLOUDFRONT") {
			continue
		}
		_, network, err := net.ParseCIDR(strings.TrimSpace(prefix.IPPrefix))
		if err != nil || network.IP.To4() == nil {
			continue
		}
		out = append(out, network)
	}
	return out, nil
}

// samplePrefixAddresses 在前缀之间轮转取样，总数不超过 limit。
//
// 前缀顺序由 AWS 清单给定，轮转取首 / 中 / 末三个位置里的两个，避免
// 一轮抽样全落在各网段的最前面（同一台边缘机房的概率更高）。
func samplePrefixAddresses(prefixes []*net.IPNet, limit int) []net.IP {
	if limit <= 0 {
		return nil
	}
	out := make([]net.IP, 0, limit)
	seen := make(map[string]struct{}, limit)
	for i, network := range prefixes {
		for _, ip := range pickPrefixAddresses(network, i%3) {
			if len(out) >= limit {
				return out
			}
			key := ip.String()
			if _, dup := seen[key]; dup {
				continue
			}
			seen[key] = struct{}{}
			out = append(out, ip)
		}
	}
	return out
}

// pickPrefixAddresses 取前缀内的两个地址：offset 决定从「首 / 中 / 末」哪一位开始轮转。
func pickPrefixAddresses(network *net.IPNet, offset int) []net.IP {
	base := network.IP.To4()
	if base == nil {
		return nil
	}
	ones, bits := network.Mask.Size()
	if bits != 32 || ones < 0 || ones > bits {
		return nil
	}
	hostBits := bits - ones
	// /0~/7 这种超大片不需要真的把末地址算到 2^32：抽样只关心首 / 中 / 末，
	// 截到 24 位足够（仍在原网段内），还能避免位移溢出。
	if hostBits > 24 {
		hostBits = 24
	}
	total := uint64(1) << uint(hostBits)
	if total == 0 {
		total = 1
	}
	start := uint64(binary.BigEndian.Uint32(base))
	deltas := []uint64{0, total / 2, total - 1}

	out := make([]net.IP, 0, discoverMaxPerPrefix)
	used := make(map[uint64]struct{}, discoverMaxPerPrefix)
	for step := 0; step < len(deltas) && len(out) < discoverMaxPerPrefix; step++ {
		delta := deltas[(offset+step)%len(deltas)]
		if _, dup := used[delta]; dup {
			continue
		}
		used[delta] = struct{}{}
		out = append(out, offsetIPv4(uint32(start+delta)))
	}
	return out
}

// offsetIPv4 把 uint32 还原成 net.IP。
func offsetIPv4(value uint32) net.IP {
	ip := make(net.IP, net.IPv4len)
	binary.BigEndian.PutUint32(ip, value)
	return ip
}

// probeCandidates 并发自证，只返回通过者并按延迟升序。
//
// 并发度与单 IP 超时复用池里的 probeConcurrency / probeTimeout，
// 与拨号前的自证保持同一口径，避免「发现时通、拨号时不通」。
func (p *IPPool) probeCandidates(ctx context.Context, host string, ips []net.IP) []VerifiedIP {
	results := make([]VerifiedIP, 0, len(ips))
	var mu sync.Mutex
	var wg sync.WaitGroup
	sem := make(chan struct{}, probeConcurrency)

	for _, ip := range ips {
		ip := ip
		wg.Add(1)
		go func() {
			defer wg.Done()
			sem <- struct{}{}
			defer func() { <-sem }()

			probeCtx, cancel := context.WithTimeout(ctx, probeTimeout)
			defer cancel()
			start := time.Now()
			if err := p.probe(probeCtx, host, ip); err != nil {
				return
			}
			mu.Lock()
			results = append(results, VerifiedIP{IP: ip.String(), Latency: time.Since(start)})
			mu.Unlock()
		}()
	}
	wg.Wait()

	sort.SliceStable(results, func(i, j int) bool {
		if results[i].Latency == results[j].Latency {
			return results[i].IP < results[j].IP
		}
		return results[i].Latency < results[j].Latency
	})
	return results
}
