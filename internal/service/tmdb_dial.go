package service

// TMDb 域名（api.themoviedb.org / api.tmdb.org）在本机遇到了 DNS 污染：
// 系统解析返回 173.252.88.133（Facebook 的地址），TCP 完全不通，表现是
// TMDb 抓取全部超时、首页空白。不允许改系统 hosts，也不强制走代理，于是
// 给 TMDb 专用的 HTTP client 注入「DoH 取候选 + 自证 + 按 IP 直连」的拨号器。
//
// 注意：只替换 Transport 的 DialContext（拨号目标），URL、Host 头、TLS SNI
// 全部保持原域名。把 URL 中的域名改写成 IP 会让 CloudFront 直接 403。
//
// 开关 / 调参：
//   - MEBOX_TMDB_DOH=0        关闭整套钉选，恢复系统解析
//   - MEBOX_TMDB_DOH=<URL>    换 DoH 端点（必须带 ://，如 https://doh.pub/dns-query）
//   - MEBOX_TMDB_IPS=a,b,c    手动钉候选 IP，优先级最高
//   - MEBOX_TMDB_RANGES_URL=<URL>  换 CloudFront 网段清单（默认 AWS 官方）
//   - MEBOX_TMDB_AUTOIPS=0    关闭 IP 自动发现与定期自维护
//
// 候选优先级：MEBOX_TMDB_IPS > 数据库 netx.tmdb_ips（自动发现 / 手动选取）>
// 内置静态表 > DoH。落库名单由 internal/service/netx_admin.go 维护，写入后
// 通过 netx.DefaultPool().SetApplied 立即生效——拨号器与服务层共用这个池。
//
// 优先级：secrets.tmdb_api_proxy（上游反代）> 本文件钉选 > 系统默认解析。
// 反代配置非空时完全不动 Transport；api_configs 里的自定义 base_url 因为
// 主机名不在钉子名单里，拨号器会原样透传，同样不会误钉。

import (
	"net"
	"net/http"
	"net/url"
	"os"
	"strings"

	"go.uber.org/zap"

	"github.com/truewhile/MeBox/internal/config"
	"github.com/truewhile/MeBox/internal/netx"
)

// defaultTMDbBase 是未配置反代时的默认 API 地址。
const defaultTMDbBase = "https://api.themoviedb.org/3"

// tmdbDOHDisabled 判断是否通过环境变量 MEBOX_TMDB_DOH 关闭钉选。
// 只有显式的 0 / false / off / no 才算关闭；URL 值表示换端点，不算关闭。
func tmdbDOHDisabled() bool {
	switch strings.ToLower(strings.TrimSpace(os.Getenv("MEBOX_TMDB_DOH"))) {
	case "0", "false", "off", "no":
		return true
	default:
		return false
	}
}

// tmdbPinEligible 判断给定 base URL 是否是 TMDb 官方域名。
// 自定义反代 / 镜像的 base 不打钉子，直接走它。
func tmdbPinEligible(base string) bool {
	if strings.TrimSpace(base) == "" {
		base = defaultTMDbBase
	}
	parsed, err := url.Parse(base)
	if err != nil {
		return false
	}
	switch strings.ToLower(parsed.Hostname()) {
	case "api.themoviedb.org", "api.tmdb.org":
		return true
	default:
		return false
	}
}

// shouldPinTMDb 汇总启用条件：未配置反代、未手动关闭、base 是官方域名。
func shouldPinTMDb(cfg *config.Config) bool {
	if cfg == nil || tmdbDOHDisabled() {
		return false
	}
	if strings.TrimSpace(cfg.Secrets.TMDbAPIProxy) != "" {
		// 上游已有可用反代，按原逻辑直接走它，不叠加 IP 钉选。
		return false
	}
	return tmdbPinEligible(cfg.Secrets.TMDbAPIProxy)
}

// withTMDBDirectDial 给底层 Transport 注入 TMDb 专用拨号器。
//
// base 是 *http.Transport 时克隆一份再改 DialContext，避免影响共享的默认
// Transport；不是 *http.Transport 时无法注入 DialContext，包一层透传的
// roundTripper，行为保持不变。
func withTMDBDirectDial(base http.RoundTripper, log *zap.Logger) http.RoundTripper {
	if base == nil {
		base = http.DefaultTransport
	}
	transport, ok := base.(*http.Transport)
	if !ok {
		return passthroughTransport{base: base}
	}
	dialer := netx.NewPinnedDialerWithPool(netx.DefaultPool(), netx.TMDbHosts...)
	dialer.OnConnect = func(host string, ip net.IP) {
		if log != nil {
			log.Info("tmdb: 钉选直连命中，绕过 DNS 污染",
				zap.String("host", host), zap.String("ip", ip.String()))
		}
	}
	clone := transport.Clone()
	clone.DialContext = dialer.DialContext
	return clone
}

// passthroughTransport 原样转发请求；保留这个类型是为了让「无法注入
// DialContext」的 Transport 也有统一形态，后续扩展时不必改调用方。
type passthroughTransport struct {
	base http.RoundTripper
}

// RoundTrip 直接交给底层 RoundTripper。
func (t passthroughTransport) RoundTrip(req *http.Request) (*http.Response, error) {
	return t.base.RoundTrip(req)
}
