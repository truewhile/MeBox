package netx

import "net"

// TMDbHosts 是默认纳入直连名单的 TMDb 域名。
//
// image.tmdb.org 本身直连可达，但放进名单逻辑一致，以后图片侧复用拨号器时
// 不需要再改代码。
var TMDbHosts = []string{
	"api.themoviedb.org",
	"api.tmdb.org",
	"image.tmdb.org",
}

// staticTMDbIPs 是候选池里的静态来源（优先级低于 MEBOX_TMDB_IPS、高于 DoH）。
//
// 2026-12-04 实测可用（curl --resolve <host>:443:<ip> 返回 200 / 404，说明 TLS
// 与路由正常），会过期，仅作候选；但国内 DoH 的答案本身中毒（aliyun 返回
// Twitter / Facebook 段、doh.pub 返回 Dropbox 段），静态表反而是最可靠的一路。
// 这些都是 CloudFront / BunnyCDN 边缘节点，换节点不影响证书与 Host 校验。
var staticTMDbIPs = map[string][]net.IP{
	"api.themoviedb.org": {
		net.IPv4(13, 226, 244, 10),
		net.IPv4(13, 226, 244, 108),
		net.IPv4(18, 65, 159, 31),
		net.IPv4(108, 138, 246, 125),
		net.IPv4(52, 84, 166, 71),
		net.IPv4(13, 226, 244, 15),
		net.IPv4(18, 65, 2, 5),
	},
	"api.tmdb.org": {
		net.IPv4(18, 172, 185, 22),
		net.IPv4(18, 172, 185, 121),
		net.IPv4(18, 172, 185, 123),
		net.IPv4(18, 172, 185, 5),
	},
	"image.tmdb.org": {
		net.IPv4(143, 244, 50, 210),
		net.IPv4(143, 244, 50, 83),
		net.IPv4(143, 244, 50, 211),
	},
}
