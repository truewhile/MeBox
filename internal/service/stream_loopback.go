package service

import (
	"context"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net"
	"net/http"
	"net/url"
	"strconv"
	"strings"
	"sync"
	"time"

	"go.uber.org/zap"

	"github.com/truewhile/MeBox/internal/model"
	"github.com/truewhile/MeBox/internal/repository"
	"github.com/truewhile/MeBox/internal/service/cloud"
)

// 回环播放目标不外泄。
//
// .strm 内容是扫描时写死的：OpenList 端点如果配成回环地址（localhost /
// 127.0.0.0/8 / ::1），生成出来的播放地址就指向这台机器自己。本机访问没问题，
// 但局域网里的手机/电视跟着 302 去连 localhost，连的是**它自己**的回环口，必然
// 被拒（客户端侧表现为每 5 秒重试一次）。
//
// 处置按「能播优先」的顺序：
//  1. 服务端跟随一次 302，把 CDN 直链交给客户端（CDN 是公网绝对地址，与
//     局域网 IP 无关，天然免疫 DHCP 换 IP）；
//  2. 跟随失败 → 退回本服务的流式代理，客户端只认 MeBox 自己的地址；
//  3. 都失败 → 把 host 换成当前请求的 host，绝不把回环地址交给客户端。
const (
	// loopbackProbeTimeout 是「服务端跟随回环目标」的总等待上限。起播是同步
	// 阻塞路径：宁可超时退回代理，也不能把播放卡在探测上。
	loopbackProbeTimeout = 5 * time.Second
	// loopbackProbeMaxHops 是跟随跳数上限。OpenList → CDN 正常只有一跳；给到
	// 3 是为了容纳「相对 Location 再跳一次」的部署，同时防环状重定向。
	loopbackProbeMaxHops = 3
	// loopbackDirectLinkCacheCapacity 是「回环目标 → CDN 直链」缓存条数上限。
	// 256 条覆盖一个媒体库的常见播放面（每条约 200 字节），超出按最早过期淘汰。
	loopbackDirectLinkCacheCapacity = 256
	// loopbackDirectLinkCacheDefaultTTL 是缓存默认寿命。实测（2026-12-11）：
	// OpenList 302 出来的 CDN 直链带 `t=<unix 秒>`，值恒为「请求时刻 + 168h」，
	// 即直链自身有效期 7 天；而现场换链平均 406ms（MeBox 自身只占 8ms），是起播
	// 慢的主因。60 秒缓存纯属浪费，取 30 分钟：足够覆盖「同一部片重连/续播/多人
	// 同时看」，又不至于把可能被上游提前作废的链留太久。
	loopbackDirectLinkCacheDefaultTTL = 30 * time.Minute
	// loopbackDirectLinkCacheMaxTTL 是设置项上限：直链自身活 7 天，允许管理员
	// 放宽到 24 小时；再长没有意义，缓存住反而把「过期链」发给客户端。
	loopbackDirectLinkCacheMaxTTL = 24 * time.Hour
	// loopbackDirectLinkCacheExpiryMargin 是「CDN 自己快过期」的余量：命中的链
	// 剩余寿命不足 30 秒就当作未命中重新换一次，避免客户端刚起播就被 CDN 403。
	loopbackDirectLinkCacheExpiryMargin = 30 * time.Second
)

// loopbackDirectLinkCacheTTLForTest 仅测试用：非 0 时覆盖设置项里的 TTL，
// 用来验证「过期后重新换链」而不必等 60 秒。
var loopbackDirectLinkCacheTTLForTest time.Duration

// loopbackProbeClient 只用于探测回环端点：不读响应体、自己控制跳数。
var loopbackProbeClient = &http.Client{
	Timeout: loopbackProbeTimeout,
	Transport: &http.Transport{
		// 回环/内网地址绝不能走系统代理：代理多半在另一台机器上，它看到的
		// 127.0.0.1 是代理自己。
		Proxy:               nil,
		DialContext:         (&net.Dialer{Timeout: 3 * time.Second}).DialContext,
		TLSClientConfig:     outboundTLSConfig(),
		TLSHandshakeTimeout: 5 * time.Second,
		MaxIdleConnsPerHost: 2,
		IdleConnTimeout:     30 * time.Second,
	},
	// 一旦 Location 指向外部 CDN 就立刻返回，不去拉它的响应体：探测里读一次
	// 大文件等于白白拉一遍片头。
	CheckRedirect: func(*http.Request, []*http.Request) error {
		return http.ErrUseLastResponse
	},
}

// loopbackHostname 判断 host 是否只对本机有意义：localhost / 127.0.0.0/8 /
// ::1，以及通配地址 0.0.0.0 / ::（客户端拿到同样是连自己）。
func loopbackHostname(host string) bool {
	host = strings.ToLower(strings.Trim(strings.TrimSpace(host), "[]"))
	if host == "" {
		return false
	}
	if host == "localhost" || strings.HasSuffix(host, ".localhost") {
		return true
	}
	ip := net.ParseIP(host)
	if ip == nil {
		return false
	}
	return ip.IsLoopback() || ip.IsUnspecified()
}

// loopbackEndpoint 是配置里的一个本机 OpenList 端点。
type loopbackEndpoint struct {
	scheme string
	host   string // 含端口，如 localhost:5244
}

// loopbackEndpoints 汇总「本机 OpenList 端点」，按**端口**归一化。
//
// 回环别名（localhost / 127.0.0.0/8 / ::1）是同一台机器的同一个监听口，只有
// 端口能区分服务。v1 按 host:port 字符串精确比对，于是 .strm 里用 127.0.0.1
// 写的那批（生产库 272 条）被判成「外部目标」，直接播不了。这里只收回环配置、
// 按端口建索引，并记住配置里的 scheme+host 供后续规范化使用。
func loopbackEndpoints(ctx context.Context, repo *repository.Container) map[string]loopbackEndpoint {
	out := make(map[string]loopbackEndpoint, 4)
	add := func(raw string) {
		raw = strings.TrimSpace(raw)
		if raw == "" {
			return
		}
		if !strings.Contains(raw, "://") {
			raw = "http://" + strings.TrimPrefix(raw, "//")
		}
		u, err := url.Parse(raw)
		if err != nil || u.Host == "" {
			return
		}
		// 只收回环配置：strm.base_url 若配成局域网地址，那台机器的同端口不该让
		// 我们把 127.0.0.1:<port> 当成自家 OpenList。
		if !loopbackHostname(u.Hostname()) {
			return
		}
		port := endpointPort(u)
		if port == "" {
			return
		}
		scheme := strings.ToLower(strings.TrimSpace(u.Scheme))
		if scheme == "" {
			scheme = "http"
		}
		out[port] = loopbackEndpoint{scheme: scheme, host: u.Host}
	}
	if repo != nil && repo.Setting != nil {
		if v, err := repo.Setting.Get(ctx, StrmSettingBaseURL); err == nil {
			add(v)
		}
	}
	if repo != nil && repo.StrmAccount != nil {
		if accounts, err := repo.StrmAccount.List(ctx); err == nil {
			for i := range accounts {
				raw := strings.TrimSpace(accounts[i].Config)
				if raw == "" {
					continue
				}
				cfg := map[string]string{}
				if err := json.Unmarshal([]byte(raw), &cfg); err != nil {
					continue
				}
				for _, key := range []string{"server", "url", "api_url", "webdav_url"} {
					add(cfg[key])
				}
			}
		}
	}
	return out
}

// endpointPort 归一化端口：没显式写端口时按 scheme 补 80/443。
func endpointPort(u *url.URL) string {
	if u == nil {
		return ""
	}
	if port := strings.TrimSpace(u.Port()); port != "" {
		return port
	}
	if strings.EqualFold(strings.TrimSpace(u.Scheme), "https") {
		return "443"
	}
	return "80"
}

// loopbackEndpointFor 判断目标是否指向某个本机端点：host 是回环，且端口在已
// 配置集合里。命中返回该端点（供规范化用），不命中返回 false。
func loopbackEndpointFor(endpoints map[string]loopbackEndpoint, u *url.URL) (loopbackEndpoint, bool) {
	if u == nil || len(endpoints) == 0 || !loopbackHostname(u.Hostname()) {
		return loopbackEndpoint{}, false
	}
	ep, ok := endpoints[endpointPort(u)]
	return ep, ok
}

// normalizeLoopbackTarget 把目标对齐到配置端点：scheme 与 host 换成配置里的
// 那一个，路径与查询串原样保留。
//
// 为什么要换：OpenList 的 Host 白名单、自签证书名与它自己的重定向基址都是按
// 配置值写的。拿别名（127.0.0.1 / ::1）去 HEAD 可能被 403，或者被 301 到配置
// host 上多跳一次。统一成配置值后，请求头、证书、Location 基址都对得上。
func normalizeLoopbackTarget(u *url.URL, ep loopbackEndpoint) *url.URL {
	if u == nil || ep.host == "" {
		return u
	}
	clone := *u
	clone.Scheme = ep.scheme
	clone.Host = ep.host
	return &clone
}

// isInternalLoopbackPlayTarget 报告播放目标是否指向「本机上的 OpenList 端点」：
// host 是回环且端口命中已配置端点（回环别名互认）。
//
// 本服务自己的播放端点（/api/strm/play/… 等）不在此列：它们由
// normalizeCloudPlayTarget 相对化后重新指向当前请求的 host，比在服务端多跳
// 一次更可靠。
func isInternalLoopbackPlayTarget(ctx context.Context, repo *repository.Container, raw string) bool {
	u, err := url.Parse(strings.TrimSpace(raw))
	if err != nil || u == nil || u.Host == "" {
		return false
	}
	if isPlaybackAPIPath(u.Path) {
		return false
	}
	_, ok := loopbackEndpointFor(loopbackEndpoints(ctx, repo), u)
	return ok
}

// followLoopbackTarget 在服务端对（已规范化的）回环目标跟随 3xx，返回可交给
// 客户端的绝对地址；跟不到 CDN 直链时返回错误，由调用方走代理/502 兜底。
func (s *StreamService) followLoopbackTarget(ctx context.Context, current *url.URL, endpoints map[string]loopbackEndpoint, userAgent string) (string, error) {
	if current == nil || current.Host == "" {
		return "", errors.New("无效的播放目标")
	}
	var lastErr error
	for hop := 0; hop < loopbackProbeMaxHops; hop++ {
		status, location, err := probePlaybackTarget(ctx, current.String(), userAgent)
		if err != nil {
			return "", err
		}
		if location == "" {
			// 200/206：OpenList 自己在发文件（本地存储 / 代理模式）。地址仍
			// 是回环，客户端拿不到，只能交给服务端代理。
			return "", fmt.Errorf("回环目标直接返回 http %d，没有可用的 CDN 跳转", status)
		}
		next, err := current.Parse(location)
		if err != nil {
			return "", fmt.Errorf("解析 CDN 跳转地址失败: %w", err)
		}
		if !loopbackHostname(next.Hostname()) {
			// 已经跳离本机：公网 CDN 直链，与局域网 IP 无关，可直接交给客户端。
			if scheme := strings.ToLower(strings.TrimSpace(next.Scheme)); scheme != "http" && scheme != "https" {
				return "", fmt.Errorf("CDN 跳转地址协议不支持: %s", next.Scheme)
			}
			return next.String(), nil
		}
		ep, ok := loopbackEndpointFor(endpoints, next)
		if !ok {
			// 跳到了另一个回环地址（端口不在配置里）：客户端同样连不上，不能下发。
			return "", fmt.Errorf("回环目标跳向了另一个本机地址: %s", next.Host)
		}
		aligned := normalizeLoopbackTarget(next, ep)
		if s != nil && s.log != nil && aligned.String() != next.String() {
			s.log.Debug("strm redirect endpoint normalized",
				zap.String("from", loggablePlayTarget(next.String())),
				zap.String("to", loggablePlayTarget(aligned.String())))
		}
		current = aligned
		lastErr = fmt.Errorf("回环目标仍在跳向本机端点: %s", current.Host)
	}
	if lastErr == nil {
		lastErr = errors.New("回环目标重定向次数过多")
	}
	return "", lastErr
}

// probePlaybackTarget 发一次 HEAD 取状态码与 Location；服务不支持 HEAD 时
// 用「只要 1 个字节」的 GET 重试。
func probePlaybackTarget(ctx context.Context, raw, userAgent string) (int, string, error) {
	status, location, err := doProbePlaybackTarget(ctx, http.MethodHead, raw, userAgent)
	if err != nil {
		return 0, "", err
	}
	if status == http.StatusMethodNotAllowed || status == http.StatusNotImplemented {
		return doProbePlaybackTarget(ctx, http.MethodGet, raw, userAgent)
	}
	return status, location, nil
}

func doProbePlaybackTarget(ctx context.Context, method, raw, userAgent string) (int, string, error) {
	req, err := http.NewRequestWithContext(ctx, method, raw, nil)
	if err != nil {
		return 0, "", err
	}
	req.Header.Set("Accept", "*/*")
	if method == http.MethodGet {
		req.Header.Set("Range", "bytes=0-0")
	}
	if ua := strings.TrimSpace(userAgent); ua != "" {
		req.Header.Set("User-Agent", ua)
	}
	resp, err := loopbackProbeClient.Do(req)
	if err != nil {
		return 0, "", err
	}
	defer resp.Body.Close()
	location := ""
	if resp.StatusCode >= 300 && resp.StatusCode < 400 {
		location = strings.TrimSpace(resp.Header.Get("Location"))
	}
	return resp.StatusCode, location, nil
}

// ErrCloudDirectLinkUnavailable 表示播放目标指向本机 OpenList 端点、服务端
// 换不到 CDN 直链，且没有开启「服务端转发流量」兜底。
//
// 这是**上游换链失败**，不是配置错：默认宁可报错也不偷吃服务器带宽（转发一部
// 4K 片等于把上行带宽和 CPU 全押在这台机器上，多人同时看会直接拖死）。
var ErrCloudDirectLinkUnavailable = errors.New(
	"上游直链获取失败：服务端换不到 CDN 直链，请检查 OpenList 是否在线、网盘账号是否失效；" +
		"如需由本服务转发媒体流量（会占用服务器带宽），请开启设置项 " + StrmSettingAllowProxyFallback)

// allowLoopbackProxyFallback 报告管理员是否允许「服务端转发媒体流量」兜底。
// 未配置/配置非法一律按关闭处理：默认不吃带宽。
func allowLoopbackProxyFallback(ctx context.Context, repo *repository.Container) bool {
	raw, ok := settingValue(ctx, repo, StrmSettingAllowProxyFallback)
	if !ok {
		return false
	}
	return parseBoolSetting(raw, false)
}

// writeCloudDirectLinkUnavailable 把「换不到直链且不允许转发」写成 502，
// 文案是可操作的（先查上游、再决定要不要开转发）。
func writeCloudDirectLinkUnavailable(w http.ResponseWriter) {
	if w == nil {
		return
	}
	w.Header().Set("Content-Type", "text/plain; charset=utf-8")
	setCloudRedirectNoStore(w)
	w.WriteHeader(http.StatusBadGateway)
	_, _ = io.WriteString(w, ErrCloudDirectLinkUnavailable.Error()+"\n")
}

// loopbackDirectLinkEntry 是一条缓存：换到的 CDN 直链、CDN 自己的过期时刻
// （解析不到则为零值）、缓存条目过期时刻。
type loopbackDirectLinkEntry struct {
	url       string
	expiresAt time.Time
	expires   time.Time
}

// loopbackCacheLookup 是缓存查询结果，用来区分「没有」与「快过期」两种未命中，
// 后者要单独打日志，否则排查时看不出为什么明明有缓存还去换了链。
type loopbackCacheLookup int

const (
	loopbackCacheMiss loopbackCacheLookup = iota
	loopbackCacheHit
	loopbackCacheNearExpiry
)

// loopbackDirectLinkCacheStore 是「本机 OpenList 目标 → CDN 直链」的短 TTL 缓存。
//
// 选 map + sync.Mutex 而不是 sync.Map：这张表需要「过期清扫 + 容量上限 256 +
// 按最早过期淘汰」，sync.Map 没有原子遍历删除，还得自己再套一层锁和计数，反而
// 更绕；命中路径只有一次哈希查找，播放是「每次起播一次」的 QPS，锁竞争可忽略。
type loopbackDirectLinkCacheStore struct {
	mu      sync.Mutex
	entries map[string]loopbackDirectLinkEntry
}

var loopbackDirectLinkCache = &loopbackDirectLinkCacheStore{entries: map[string]loopbackDirectLinkEntry{}}

func (c *loopbackDirectLinkCacheStore) get(key string, now time.Time, margin time.Duration) (string, loopbackCacheLookup) {
	if c == nil || key == "" {
		return "", loopbackCacheMiss
	}
	c.mu.Lock()
	defer c.mu.Unlock()
	entry, ok := c.entries[key]
	if !ok {
		return "", loopbackCacheMiss
	}
	if !entry.expires.After(now) {
		delete(c.entries, key)
		return "", loopbackCacheMiss
	}
	// CDN 自己的签名快到期了就不能再发：客户端拿到的是「还有 20 秒寿命」的链，
	// 起播一缓冲就 403，比直接重新换链更糟。
	if !entry.expiresAt.IsZero() && entry.expiresAt.Sub(now) < margin {
		delete(c.entries, key)
		return "", loopbackCacheNearExpiry
	}
	return entry.url, loopbackCacheHit
}

func (c *loopbackDirectLinkCacheStore) set(key, targetURL string, ttl time.Duration, now time.Time) {
	if c == nil || key == "" || targetURL == "" || ttl <= 0 {
		return
	}
	expiresAt := time.Time{}
	if parsed, err := url.Parse(targetURL); err == nil && parsed != nil {
		expiresAt = playbackTargetExpiry(parsed, now)
	}
	c.mu.Lock()
	defer c.mu.Unlock()
	if len(c.entries) >= loopbackDirectLinkCacheCapacity {
		for k, v := range c.entries {
			if !v.expires.After(now) {
				delete(c.entries, k)
			}
		}
		for len(c.entries) >= loopbackDirectLinkCacheCapacity {
			oldestKey := ""
			var oldest time.Time
			for k, v := range c.entries {
				if oldestKey == "" || v.expires.Before(oldest) {
					oldestKey, oldest = k, v.expires
				}
			}
			if oldestKey == "" {
				break
			}
			delete(c.entries, oldestKey)
		}
	}
	c.entries[key] = loopbackDirectLinkEntry{url: targetURL, expiresAt: expiresAt, expires: now.Add(ttl)}
}

func (c *loopbackDirectLinkCacheStore) reset() {
	if c == nil {
		return
	}
	c.mu.Lock()
	defer c.mu.Unlock()
	c.entries = map[string]loopbackDirectLinkEntry{}
}

// resetLoopbackDirectLinkCache 清空缓存（测试用，避免用例之间互相污染）。
func resetLoopbackDirectLinkCache() {
	loopbackDirectLinkCache.reset()
}

// loopbackDirectLinkCacheKey 归一化播放目标后取哈希：保留
// scheme + host:port + path + UA 指纹，**剔除全部 query**。
//
// 剔 query 的理由：sign / token / 时效参数每次换链都在变，放进 key 等于永不
// 命中；而且签名不该被当成键长期留在内存里。归一化后同一部片的不同签名请求会
// 落到同一条缓存，正好符合「同一条直链可复用」的语义。
//
// UA 必须进 key：下游 CDN（尤其 115）的直链可能绑定签发时的 User-Agent，
// 同一个目标地址对 Android / iOS / 电视端可能返回不同 Location。只按 path
// 缓存会把一个客户端的直链发给另一个客户端，表现为随机 403。
func loopbackDirectLinkCacheKey(raw, userAgent string) string {
	u, err := url.Parse(strings.TrimSpace(raw))
	if err != nil || u == nil || u.Host == "" {
		return ""
	}
	normalized := strings.ToLower(u.Scheme) + "://" + canonicalHostPort(u) + u.EscapedPath() + "|ua:" + strings.TrimSpace(userAgent)
	sum := sha256.Sum256([]byte(normalized))
	return hex.EncodeToString(sum[:16])
}

// loopbackDirectLinkCacheTTL 读 strm.direct_link_cache_ttl（秒，默认 1800=30 分钟，
// 0=关闭；超上限夹到 24 小时）。
func loopbackDirectLinkCacheTTL(ctx context.Context, repo *repository.Container) time.Duration {
	if loopbackDirectLinkCacheTTLForTest > 0 {
		return loopbackDirectLinkCacheTTLForTest
	}
	raw, ok := settingValue(ctx, repo, StrmSettingDirectLinkCacheTTL)
	if !ok || strings.TrimSpace(raw) == "" {
		return loopbackDirectLinkCacheDefaultTTL
	}
	seconds, err := strconv.Atoi(strings.TrimSpace(raw))
	if err != nil || seconds <= 0 {
		return 0
	}
	ttl := time.Duration(seconds) * time.Second
	if ttl > loopbackDirectLinkCacheMaxTTL {
		ttl = loopbackDirectLinkCacheMaxTTL
	}
	return ttl
}

// playbackTargetExpiry 从播放直链的 query 里解析 CDN 自己的过期时刻。
//
// 实测 123pan CDN 直链带 `t=<unix 秒>`，值恒为「请求时刻 + 7 天」；这里同时
// 兼容 expires/expire/exp/deadline/valid_until/ts/e 这几种常见写法，并按量级
// 识别秒 / 毫秒 / 微秒。
//
// 只接受「合理窗口」内的时间（now-24h .. now+30d）：某些签名参数恰好是纯数字
// （例如业务 ID），盲目当时间戳会把缓存永久判成过期。多个候选时取最早的那个，
// 宁可多换一次链，也不把快过期的链发出去。
func playbackTargetExpiry(u *url.URL, now time.Time) time.Time {
	if u == nil {
		return time.Time{}
	}
	earliest := time.Time{}
	for key, values := range u.Query() {
		if !isPlaybackExpiryKey(key) {
			continue
		}
		for _, raw := range values {
			when, ok := parsePlaybackExpiryValue(raw, now)
			if !ok {
				continue
			}
			if earliest.IsZero() || when.Before(earliest) {
				earliest = when
			}
		}
	}
	return earliest
}

// isPlaybackExpiryKey 判断 query 键是否可能承载过期时间。
func isPlaybackExpiryKey(key string) bool {
	switch strings.ToLower(strings.TrimSpace(key)) {
	case "t", "ts", "e", "exp", "expire", "expires", "deadline", "valid_until":
		return true
	default:
		return false
	}
}

// parsePlaybackExpiryValue 把参数值解析成绝对时间；认不出或落在不合理窗口外
// 一律当作「没有过期信息」。
func parsePlaybackExpiryValue(raw string, now time.Time) (time.Time, bool) {
	raw = strings.TrimSpace(raw)
	if raw == "" {
		return time.Time{}, false
	}
	value, err := strconv.ParseInt(raw, 10, 64)
	if err != nil || value <= 0 {
		return time.Time{}, false
	}
	candidates := []time.Time{
		time.Unix(value, 0),   // 秒
		time.UnixMilli(value), // 毫秒
		time.UnixMicro(value), // 微秒
		time.Unix(0, value),   // 纳秒
	}
	for _, when := range candidates {
		if when.Before(now.Add(-24*time.Hour)) || when.After(now.Add(30*24*time.Hour)) {
			continue
		}
		return when, true
	}
	return time.Time{}, false
}

// resolveLoopbackDirectURL 把回环目标换成 CDN 直链，走「短 TTL 缓存 → 服务端
// 跟随一次」。失败不写缓存：宁可下次重新换链，也不要把偶发故障记成结论。
//
// 入口先把目标对齐到配置端点（回环别名互认后的 canonical 形式），缓存键也用
// 对齐后的地址：这样 .strm 里写 localhost 和写 127.0.0.1 的同一条片共享一条
// 缓存，不会因为别名不同各换一次链。
func (s *StreamService) resolveLoopbackDirectURL(ctx context.Context, raw, userAgent string) (string, error) {
	raw = strings.TrimSpace(raw)
	endpoints := loopbackEndpoints(ctx, s.repo)
	current, err := url.Parse(raw)
	if err != nil || current == nil || current.Host == "" {
		return "", errors.New("无效的播放目标")
	}
	if ep, ok := loopbackEndpointFor(endpoints, current); ok {
		aligned := normalizeLoopbackTarget(current, ep)
		if s.log != nil && aligned.String() != current.String() {
			s.log.Debug("strm redirect endpoint normalized",
				zap.String("from", loggablePlayTarget(current.String())),
				zap.String("to", loggablePlayTarget(aligned.String())))
		}
		current = aligned
	}
	target := current.String()
	ttl := loopbackDirectLinkCacheTTL(ctx, s.repo)
	key := loopbackDirectLinkCacheKey(target, userAgent)
	now := time.Now()
	if ttl > 0 && key != "" {
		cached, state := loopbackDirectLinkCache.get(key, now, loopbackDirectLinkCacheExpiryMargin)
		switch state {
		case loopbackCacheHit:
			if s.log != nil {
				s.log.Info("strm redirect cache_hit",
					zap.String("target", loggablePlayTarget(target)),
					zap.Duration("ttl", ttl))
			}
			return cached, nil
		case loopbackCacheNearExpiry:
			if s.log != nil {
				s.log.Info("strm redirect cache_near_expiry",
					zap.String("target", loggablePlayTarget(target)),
					zap.Int("margin_seconds", int(loopbackDirectLinkCacheExpiryMargin/time.Second)))
			}
		default:
			if s.log != nil {
				s.log.Info("strm redirect cache_miss",
					zap.String("target", loggablePlayTarget(target)),
					zap.Duration("ttl", ttl))
			}
		}
	}
	resolved, followErr := s.followLoopbackTarget(ctx, current, endpoints, userAgent)
	if followErr != nil || resolved == "" {
		return "", followErr
	}
	if ttl > 0 && key != "" {
		loopbackDirectLinkCache.set(key, resolved, ttl, now)
	}
	return resolved, nil
}

// ResolveLoopbackDirectURL 是 /emby/Videos/{id}/stream 用的「一跳直连」入口：
// 只在目标确实是本机 OpenList 端点时返回 CDN 直链，让客户端少跟随一次 302。
//
// 返回 "" 表示必须保持原链路（公网直链、本服务自己的播放端点、解析/跟随失败）——
// 那些情况的处置（502、代理开关、相对化）都在下游 /api/stream 里，这里不重复。
func (s *StreamService) ResolveLoopbackDirectURL(ctx context.Context, mediaID, userAgent string) string {
	if s == nil || s.repo == nil || s.repo.Media == nil {
		return ""
	}
	m, err := s.repo.Media.FindByID(ctx, mediaID)
	if err != nil || m == nil {
		return ""
	}
	direct, ok := s.loopbackDirectURLForMedia(ctx, m, userAgent)
	if !ok {
		return ""
	}
	return direct
}

// PrewarmLoopbackDirectURL 把（已在手上的）媒体行的回环目标换链并写进直链缓存。
//
// PlaybackInfo 之后播放器通常还要 1–2 秒才请求 /stream；把换链（实测平均 406ms）
// 挪进这段空档，起播就只剩纯网络耗时。返回 false 表示这条条目不需要/没预热成功，
// 调用方照旧走自己的链路。失败静默：预热只是优化。
func (s *StreamService) PrewarmLoopbackDirectURL(ctx context.Context, m *model.Media, userAgent string) bool {
	_, ok := s.loopbackDirectURLForMedia(ctx, m, userAgent)
	return ok
}

// loopbackDirectURLForMedia 是 ResolveLoopbackDirectURL / PrewarmLoopbackDirectURL
// 共用的实现：只处理「回环内部端点」目标，换链结果会进直链缓存。
func (s *StreamService) loopbackDirectURLForMedia(ctx context.Context, m *model.Media, userAgent string) (string, bool) {
	if s == nil || m == nil {
		return "", false
	}
	raw := MediaSTRMTarget(m)
	if raw == "" || !isInternalLoopbackPlayTarget(ctx, s.repo, raw) {
		return "", false
	}
	direct, err := s.resolveLoopbackDirectURL(ctx, raw, userAgent)
	if err != nil || direct == "" {
		return "", false
	}
	return direct, true
}

// serveLoopbackPlaybackTarget 处置「指向本机 OpenList 端点」的播放目标。
// handled=false 表示目标不是本机回环端点，调用方按原逻辑继续。
//
// 三条分支，按「不吃带宽优先」排序：
//  1. 跟随成功 → 302 CDN 直链（只有一次 HEAD，零媒体流量）；
//  2. 跟随失败 + strm.allow_proxy_fallback=true → 服务端转发（显式开启才用）；
//  3. 其余 → 502 + 可操作文案，绝不偷偷代理、也绝不把回环地址交给客户端。
func (s *StreamService) serveLoopbackPlaybackTarget(w http.ResponseWriter, r *http.Request, raw string) (bool, error) {
	if s == nil || r == nil {
		return false, nil
	}
	ctx := r.Context()
	if !isInternalLoopbackPlayTarget(ctx, s.repo, raw) {
		return false, nil
	}
	resolved, err := s.resolveLoopbackDirectURL(ctx, raw, r.Header.Get("User-Agent"))
	if err == nil && resolved != "" {
		if s.log != nil {
			s.log.Info("strm redirect rewritten",
				zap.String("from", loggablePlayTarget(raw)),
				zap.String("to", loggablePlayTarget(resolved)))
		}
		setCloudRedirectNoStore(w)
		http.Redirect(w, r, resolved, http.StatusFound)
		return true, nil
	}
	if err == nil {
		err = errors.New("回环目标没有可用的 CDN 直链")
	}
	allowProxy := allowLoopbackProxyFallback(ctx, s.repo)
	if allowProxy && s.strmProxy != nil {
		if s.log != nil {
			s.log.Warn("strm redirect fallback",
				zap.String("reason", "follow_failed"),
				zap.String("proxy_fallback", "enabled"),
				zap.String("target", loggablePlayTarget(raw)),
				zap.Error(err))
		}
		proxyErr := s.strmProxy(ctx, w, r, &cloud.DirectLink{URL: strings.TrimSpace(raw)})
		if proxyErr != nil && s.log != nil {
			s.log.Warn("strm redirect fallback",
				zap.String("reason", "proxy_failed"),
				zap.String("target", loggablePlayTarget(raw)),
				zap.Error(proxyErr))
		}
		return true, proxyErr
	}
	// 默认路径：不转发、不 302 到回环。转发会吃掉服务器带宽，必须显式开启。
	proxyState := "disabled"
	if allowProxy {
		proxyState = "unavailable"
	}
	if s.log != nil {
		s.log.Warn("strm redirect unavailable",
			zap.String("reason", "follow_failed"),
			zap.String("proxy_fallback", proxyState),
			zap.String("target", loggablePlayTarget(raw)),
			zap.Error(err))
	}
	writeCloudDirectLinkUnavailable(w)
	return true, ErrCloudDirectLinkUnavailable
}

// guardLoopbackRedirect 是最后一道网：绝对地址只要 host 是回环/通配，就绝不
// 下发——客户端拿到会去连它自己的回环口。
//
// v1 在这里把 host 换成请求 host，结果客户端被引到 MeBox 自己的 /d/...（服务端
// 没有这个路由），必然 404；现场 23:15:27 那条 reason=loopback_target_rewritten
// 就是这么来的。现在改成返回 ok=false，由调用方写 502。
func guardLoopbackRedirect(target string) (string, bool) {
	u, err := url.Parse(strings.TrimSpace(target))
	if err != nil || u == nil || u.Host == "" {
		return target, true
	}
	if !loopbackHostname(u.Hostname()) {
		return target, true
	}
	return target, false
}

// respondLoopbackUnavailable 写 502 + 可操作文案，并记一条 warn（字段固定为
// reason / proxy_fallback / target，target 已去掉查询串，签名不进日志）。
func (s *StreamService) respondLoopbackUnavailable(w http.ResponseWriter, raw, reason, proxyState string, cause error) error {
	if s != nil && s.log != nil {
		s.log.Warn("strm redirect unavailable",
			zap.String("reason", reason),
			zap.String("proxy_fallback", proxyState),
			zap.String("target", loggablePlayTarget(raw)),
			zap.Error(cause))
	}
	writeCloudDirectLinkUnavailable(w)
	return ErrCloudDirectLinkUnavailable
}

// loggablePlayTarget 去掉查询串再进日志：CDN/OpenList 的签名与令牌都在 query
// 里，日志只需要 scheme+host+path 就够定位。
func loggablePlayTarget(raw string) string {
	u, err := url.Parse(strings.TrimSpace(raw))
	if err != nil || u == nil {
		return ""
	}
	return u.Scheme + "://" + u.Host + u.Path
}
