package service

import (
	"context"
	"net/http"
	"net/url"
	"os"
	"strings"
	"time"

	"github.com/truewhile/MeBox/internal/model"
	"github.com/truewhile/MeBox/internal/repository"
	"github.com/truewhile/MeBox/internal/service/cloud115"
)

// ServeFile streams the file backing the given media ID using
// http.ServeContent so HEAD / Range / If-Modified-Since are handled for free.
//
// When the media row has a STRMURL set we redirect (302) to that URL
// instead of opening a local file. This lets WebDAV / Alist / S3 / HTTP
// direct links flow through the rest of the player UI unchanged.
func (s *StreamService) ServeFile(w http.ResponseWriter, r *http.Request, mediaID string) error {
	return s.ServeFileWithCloudMode(w, r, mediaID, "")
}

// PickCodeFromPlayTarget 从 /api/strm/play/... 形式的播放目标里取出 pickcode。
// 115 直链缓存按 pickcode 分键，客户端要求强制换链时用它定位缓存条目。
func PickCodeFromPlayTarget(raw string) string {
	u, err := url.Parse(strings.TrimSpace(raw))
	if err != nil || u == nil {
		return ""
	}
	return strings.TrimSpace(u.Query().Get("pickcode"))
}

// directLinkRefreshMinAge 是「强制换链」的最小间隔：缓存条目刚写入不久就
// 收到换链请求时忽略它，避免客户端重试风暴把 115 换链接口打出突发。
// 测试会临时改成 0，让「CDN 拒绝 → 立刻换链」的路径可验证。
var directLinkRefreshMinAge = 30 * time.Second

// wantsFreshLink 判断客户端是否要求跳过直链缓存重新换链（`?refresh=1`）。
//
// 115 直链只有 30 分钟有效期，客户端拿到过期直链被 CDN 403 后需要一条新链；
// 正常路径下缓存会先于直链过期，这里是客户端上报失败时的兜底。
func wantsFreshLink(r *http.Request) bool {
	if r == nil {
		return false
	}
	switch strings.ToLower(strings.TrimSpace(r.URL.Query().Get("refresh"))) {
	case "1", "true", "yes":
		return true
	default:
		return false
	}
}

// InvalidateMediaLinkCache 清除媒体播放目标对应的云盘直链缓存，让下一次解析
// 重新换链。非云盘/无 pickcode 的媒体是空操作。
func InvalidateMediaLinkCache(m *model.Media) {
	pickCode := PickCodeFromPlayTarget(MediaSTRMTarget(m))
	if pickCode == "" {
		return
	}
	cloud115.ClearDownloadURLCacheIfOlderThan(pickCode, directLinkRefreshMinAge)
}

// MediaSTRMTarget 返回媒体行固化的 STRM 播放目标。STRMURL 为空时回读本地
// .strm 文件内容兜底（扫描时内容解析失败的行只剩 Container=strm + Path），
// 仍拿不到返回空串。
func MediaSTRMTarget(m *model.Media) string {
	if m == nil {
		return ""
	}
	if raw := strings.TrimSpace(m.STRMURL); raw != "" {
		return raw
	}
	path := strings.TrimSpace(m.Path)
	if strings.HasSuffix(strings.ToLower(path), ".strm") {
		if target, err := readLocalSTRMTarget(path); err == nil {
			return strings.TrimSpace(target)
		}
	}
	return ""
}

func (s *StreamService) ServeFileWithCloudMode(w http.ResponseWriter, r *http.Request, mediaID, cloudMode string) error {
	m, err := s.repo.Media.FindByID(r.Context(), mediaID)
	if err != nil {
		return err
	}
	if m == nil {
		return ErrMediaNotFound
	}
	strmURL := MediaSTRMTarget(m)
	if strmURL != "" && playableSTRMTarget(r.Context(), s.repo, strmURL, m) {
		if !cloudPlaybackModeEnabled(r.Context(), s.repo, cloudMode) {
			return ErrCloudPlaybackDisabled
		}
		// 能在服务端换到最终直链就直接 302 过去：客户端少跟随一次 302，等于
		// 省掉一次「DNS+TCP+TLS+请求」的往返。解析结果同时写进 strm 层直链
		// 缓存，后续 /api/strm/play 请求直接命中。
		// `?refresh=1` 表示客户端手上的直链已经失效（被 CDN 403），要求丢掉
		// 缓存重新换链。
		if wantsFreshLink(r) {
			InvalidateMediaLinkCache(m)
		}
		if direct, ok := s.resolveDirectPlayTargetURL(r, strmURL); ok {
			guarded, safe := guardLoopbackRedirect(direct)
			if !safe {
				return s.respondLoopbackUnavailable(w, strmURL, "resolved_target_is_loopback", "disabled", nil)
			}
			setCloudRedirectNoStore(w)
			http.Redirect(w, r, guarded, http.StatusFound)
			return nil
		}
		// 指向本机 OpenList 端点（.strm 里固化了回环地址 + OpenList 端口）的
		// 目标只有本机自己可达：直接 302 出去，局域网客户端会去连自己的回环口，
		// 必然失败。这里先在服务端换到 CDN 直链，换不到再退回服务端代理
		// （见 serveLoopbackPlaybackTarget）。
		if handled, err := s.serveLoopbackPlaybackTarget(w, r, strmURL); handled {
			return err
		}
		// 云盘播放 URL 先规范化为相对路径，免疫扫描时固化的旧 host；
		// 指向别的 MeBox 实例的地址保持原样，按第三方直链透传。
		target := normalizeCloudPlayTarget(r.Context(), s.repo, s.cfg, r, strmURL)
		target = withAuthTokenForInternalRedirect(target, r, PublicServerURL(r.Context(), s.repo, s.cfg))
		final := absoluteInternalRedirect(target, r)
		guarded, safe := guardLoopbackRedirect(final)
		if !safe {
			// 走到这里说明目标仍指向回环（端口不在配置端点里、或本机别名）：
			// 不能下发，也不能像 v1 那样改写成请求 host（必然 404）。
			return s.respondLoopbackUnavailable(w, strmURL, "redirect_target_is_loopback", "disabled", nil)
		}
		setCloudRedirectNoStore(w)
		http.Redirect(w, r, guarded, http.StatusFound)
		return nil
	}
	pathLower := strings.ToLower(strings.TrimSpace(m.Path))
	if strings.HasPrefix(pathLower, "cloud://") ||
		strings.HasSuffix(pathLower, ".strm") ||
		strings.EqualFold(strings.TrimSpace(m.Container), "strm") {
		// 云盘/STRM 媒体没有本地视频文件可回退；走到这里说明 STRM 播放被关闭
		// 或播放目标缺失（.strm 内容解析失败）。绝不能把 .strm 文本文件当视频
		// 流出去，返回明确错误而不是笼统的「文件不存在」，处理器据此回
		// 502 + 原因，方便用户在播放器/日志里定位。
		return ErrCloudPlaybackUnavailable
	}
	f, err := os.Open(m.Path)
	if err != nil {
		return ErrMediaNotFound
	}
	defer f.Close()
	stat, err := f.Stat()
	if err != nil {
		return err
	}
	w.Header().Set("Accept-Ranges", "bytes")
	w.Header().Set("Content-Disposition", "inline")
	w.Header().Set("X-Content-Type-Options", "nosniff")
	http.ServeContent(w, r, stat.Name(), stat.ModTime(), f)
	return nil
}

func setCloudRedirectNoStore(w http.ResponseWriter) {
	if w == nil {
		return
	}
	w.Header().Set("Cache-Control", "no-store, no-cache, must-revalidate, max-age=0")
	w.Header().Set("Pragma", "no-cache")
	w.Header().Set("Expires", "0")
}

// directPlayResolveTimeout 是服务端换链的等待上限。115 开放平台在跨太平洋线路
// 上单次换链实测 0.4–1.1s，这里给足余量；一旦超时就回退到原来的 strm 端点跳转，
// 由 /api/strm/play 再去换链，最坏情况只是回到改动前的行为。
const directPlayResolveTimeout = 10 * time.Second

// directPlayInfoResolveTimeout 是播放地址响应（/api/playback/{id}/info）里
// 预换链的等待上限。这条路径是用户点播放后的同步阻塞，宁可退回 /api/stream
// 跳转，也不能把起播卡在换链上；命中直链缓存时通常只有微秒级。
const directPlayInfoResolveTimeout = 3 * time.Second

// ResolveDirectPlayURL 尝试把媒体的 STRM/网盘目标换成客户端可直接播放的最终
// 直链，供 /api/playback/{id}/info 预置给客户端。
//
// 客户端拿到直链后可以跳过 /api/stream 的 302 往返；在高延迟/跨境链路上，
// 这一次「DNS + TCP + TLS + 请求」常常是数秒，正好落在起播关键路径上。
// 返回 false 表示必须继续走 /api/stream（本地文件、需要服务端加头的网盘、
// 解析失败或超时），行为与改动前一致。
func (s *StreamService) ResolveDirectPlayURL(r *http.Request, m *model.Media) (string, bool) {
	if s == nil || r == nil || m == nil {
		return "", false
	}
	raw := MediaSTRMTarget(m)
	if raw == "" || !playableSTRMTarget(r.Context(), s.repo, raw, m) {
		return "", false
	}
	return s.resolveDirectPlayTargetURLWithin(r, raw, directPlayInfoResolveTimeout)
}

// resolveDirectPlayTargetURL 尝试在服务端把 strm 目标解析成客户端可直接拉取的
// 最终直链，供调用方直接 302。
//
// 只在「明确的直链」上短路：需要服务端反向代理（云盘 WebDAV 等必须附加请求头）、
// 解析到本地文件、以及解析失败都会返回 false，由调用方按改动前的方式回退到
// strm 端点跳转，行为不会变差。
func (s *StreamService) resolveDirectPlayTargetURL(r *http.Request, raw string) (string, bool) {
	return s.resolveDirectPlayTargetURLWithin(r, raw, directPlayResolveTimeout)
}

func (s *StreamService) resolveDirectPlayTargetURLWithin(
	r *http.Request,
	raw string,
	timeout time.Duration,
) (string, bool) {
	if s == nil || s.strmResolve == nil || r == nil {
		return "", false
	}
	ctx, cancel := context.WithTimeout(r.Context(), timeout)
	defer cancel()
	// 必须带播放器 UA：115 直链绑定换取时的 UA，且按 UA 分键缓存，换错会拿到
	// 与播放器不匹配（或未命中缓存）的地址。
	result, err := s.strmResolve(ctx, raw, r.Header.Get("User-Agent"))
	if err != nil || result == nil || result.Proxy || result.Link == nil {
		return "", false
	}
	// 客户端只能自带 User-Agent 这类基础请求头。链接一旦要求其它头（Referer /
	// Authorization），就必须继续由服务端反向代理，不能在这里短路。
	for name := range result.Link.Headers {
		if !strings.EqualFold(strings.TrimSpace(name), "User-Agent") {
			return "", false
		}
	}
	direct := strings.TrimSpace(result.RedirectURL)
	if direct == "" {
		return "", false
	}
	return direct, true
}

func isCloudPlaybackTarget(raw string) bool {
	_, _, ok := parseCloudMediaPlaybackURL(raw)
	return ok
}

func playableSTRMTarget(ctx context.Context, repo *repository.Container, raw string, m *model.Media) bool {
	if isCloudPlaybackTarget(raw) || isHTTPPlaybackTarget(raw) {
		return true
	}
	if m != nil && strings.EqualFold(strings.TrimSpace(m.Container), "strm") {
		return true
	}
	return STRMPlaybackEnabled(ctx, repo)
}

// IsStrmMediaRow 判断媒体行是否为 .strm（远程直链）媒体：STRMURL 非空、
// container=strm 或路径以 .strm 结尾。网页播放默认直连，失败后可转码。
func IsStrmMediaRow(m *model.Media) bool {
	if m == nil {
		return false
	}
	if strings.TrimSpace(m.STRMURL) != "" {
		return true
	}
	if strings.EqualFold(strings.TrimSpace(m.Container), "strm") {
		return true
	}
	return strings.HasSuffix(strings.ToLower(strings.TrimSpace(m.Path)), ".strm")
}

func isStrmMediaRow(m *model.Media) bool {
	return IsStrmMediaRow(m)
}

func isHTTPPlaybackTarget(raw string) bool {
	u, err := url.Parse(strings.TrimSpace(raw))
	if err != nil || u == nil || !u.IsAbs() {
		return false
	}
	scheme := strings.ToLower(strings.TrimSpace(u.Scheme))
	return scheme == "http" || scheme == "https"
}
