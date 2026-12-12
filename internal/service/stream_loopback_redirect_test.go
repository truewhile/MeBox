package service

import (
	"context"
	"errors"
	"fmt"
	"io"
	"net/http"
	"net/http/httptest"
	"net/url"
	"strings"
	"sync/atomic"
	"testing"
	"time"

	"go.uber.org/zap"
	"go.uber.org/zap/zapcore"
	"go.uber.org/zap/zaptest/observer"

	"github.com/truewhile/MeBox/internal/config"
	"github.com/truewhile/MeBox/internal/service/cloud"
)

// 回环播放目标不外泄：.strm 里固化的 http://localhost:5244/d/… 只有本机
// 可达，局域网客户端跟着 302 去连自己的回环口必然失败。以下用例覆盖三条
// 处置分支与「普通公网直链行为不变」。

// 假 OpenList 302 到假 CDN：必须把 CDN 绝对地址下发给客户端，且响应里不许
// 出现任何回环地址。
func TestLoopbackPlaybackFollowsOpenListRedirectToCDN(t *testing.T) {
	const cdn = "https://cdn.example.test/media/library/SHOW-1001.mkv?sign=abc"
	var methods []string
	openList := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		methods = append(methods, r.Method)
		http.Redirect(w, r, cdn, http.StatusFound)
	}))
	defer openList.Close()

	repos := directRedirectTestRepo(t)
	if err := repos.Setting.Set(t.Context(), StrmSettingBaseURL, openList.URL); err != nil {
		t.Fatal(err)
	}
	seedCloudSTRMMedia(t, repos, "loop-cdn", openList.URL+"/d/library/SHOW-1001.mkv?sign=abc")

	svc := NewStreamService(&config.Config{}, zap.NewNop(), repos, nil)
	req := httptest.NewRequest(http.MethodGet, "http://nas.local:18080/api/stream/loop-cdn?api_key=jwt123", nil)
	req.Header.Set("User-Agent", "RodelPlayer/2.0")
	w := httptest.NewRecorder()

	if err := svc.ServeFile(w, req, "loop-cdn"); err != nil {
		t.Fatalf("ServeFile: %v", err)
	}
	if w.Code != http.StatusFound {
		t.Fatalf("status = %d, want 302", w.Code)
	}
	loc := w.Header().Get("Location")
	if loc != cdn {
		t.Fatalf("Location = %q, want the CDN link %q", loc, cdn)
	}
	for _, leaked := range []string{"localhost", "127.0.0.1", "[::1]", "0.0.0.0"} {
		if strings.Contains(loc, leaked) {
			t.Fatalf("Location = %q must not leak a loopback host (%s)", loc, leaked)
		}
	}
	if len(methods) == 0 || methods[0] != http.MethodHead {
		t.Fatalf("probe methods = %v, want a single HEAD", methods)
	}
}

// 默认不转发：跟随失败时直接 502，代理通道一次都不许调（转发=吃服务器带宽）。
func TestLoopbackPlaybackDoesNotProxyWhenFallbackDisabled(t *testing.T) {
	openList := httptest.NewServer(http.HandlerFunc(func(http.ResponseWriter, *http.Request) {}))
	base := openList.URL
	openList.Close() // 端点不可达，模拟 OpenList 挂掉/端口写错

	target := base + "/d/library/SHOW-1001.mp4?sign=abc"
	repos := directRedirectTestRepo(t)
	if err := repos.Setting.Set(t.Context(), StrmSettingBaseURL, base); err != nil {
		t.Fatal(err)
	}
	seedCloudSTRMMedia(t, repos, "loop-noproxy", target)

	var proxyCalls int32
	svc := NewStreamService(&config.Config{}, zap.NewNop(), repos, nil).
		SetStrmDirectProxy(func(_ context.Context, w http.ResponseWriter, _ *http.Request, _ *cloud.DirectLink) error {
			atomic.AddInt32(&proxyCalls, 1)
			w.WriteHeader(http.StatusPartialContent)
			_, _ = w.Write([]byte("PROXY-STREAM"))
			return nil
		})

	req := httptest.NewRequest(http.MethodGet, "http://nas.local:18080/api/stream/loop-noproxy?api_key=jwt123", nil)
	w := httptest.NewRecorder()
	err := svc.ServeFile(w, req, "loop-noproxy")
	if !errors.Is(err, ErrCloudDirectLinkUnavailable) {
		t.Fatalf("error = %v, want ErrCloudDirectLinkUnavailable", err)
	}
	if n := atomic.LoadInt32(&proxyCalls); n != 0 {
		t.Fatalf("proxy fallback must stay off by default, got %d calls", n)
	}
	if w.Code != http.StatusBadGateway {
		t.Fatalf("status = %d, want 502", w.Code)
	}
	if loc := w.Header().Get("Location"); loc != "" {
		t.Fatalf("502 must not redirect anywhere, got Location %q", loc)
	}
	if body := w.Body.String(); !strings.Contains(body, StrmSettingAllowProxyFallback) {
		t.Fatalf("body = %q, want an actionable hint naming %s", body, StrmSettingAllowProxyFallback)
	}
}

// 只有把 strm.allow_proxy_fallback 打开才转发：响应体是代理通道写出的内容。
func TestLoopbackPlaybackProxiesOnlyWhenFallbackEnabled(t *testing.T) {
	openList := httptest.NewServer(http.HandlerFunc(func(http.ResponseWriter, *http.Request) {}))
	base := openList.URL
	openList.Close()

	target := base + "/d/library/SHOW-1001.mp4?sign=abc"
	repos := directRedirectTestRepo(t)
	if err := repos.Setting.Set(t.Context(), StrmSettingBaseURL, base); err != nil {
		t.Fatal(err)
	}
	if err := repos.Setting.Set(t.Context(), StrmSettingAllowProxyFallback, "true"); err != nil {
		t.Fatal(err)
	}
	seedCloudSTRMMedia(t, repos, "loop-proxy", target)

	var proxied string
	svc := NewStreamService(&config.Config{}, zap.NewNop(), repos, nil).
		SetStrmDirectProxy(func(_ context.Context, w http.ResponseWriter, _ *http.Request, link *cloud.DirectLink) error {
			if link == nil {
				t.Fatal("proxy link must not be nil")
			}
			proxied = link.URL
			w.Header().Set("Accept-Ranges", "bytes")
			w.WriteHeader(http.StatusPartialContent)
			_, _ = w.Write([]byte("PROXY-STREAM"))
			return nil
		})

	req := httptest.NewRequest(http.MethodGet, "http://nas.local:18080/api/stream/loop-proxy?api_key=jwt123", nil)
	w := httptest.NewRecorder()
	if err := svc.ServeFile(w, req, "loop-proxy"); err != nil {
		t.Fatalf("ServeFile: %v", err)
	}
	if proxied != target {
		t.Fatalf("proxied url = %q, want the loopback target proxied server-side", proxied)
	}
	if w.Code != http.StatusPartialContent {
		t.Fatalf("status = %d, want the proxied 206", w.Code)
	}
	if body := w.Body.String(); body != "PROXY-STREAM" {
		t.Fatalf("body = %q, want the proxied stream", body)
	}
	if loc := w.Header().Get("Location"); loc != "" {
		t.Fatalf("proxied response must not redirect, got Location %q", loc)
	}
}

// 默认路径下 MeBox 连上游 body 的一个字节都不读：假 OpenList 忽略 Range 直接吐
// 8 MiB，客户端只拿到 502 文案，计数器必须停在 0。
func TestLoopbackPlaybackNeverForwardsBytesByDefault(t *testing.T) {
	var headCalls, getCalls int32
	openList := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.Method == http.MethodHead {
			// 逼出「HEAD 不支持 → GET + Range」这条路径，否则 HEAD 天然没有 body。
			atomic.AddInt32(&headCalls, 1)
			w.WriteHeader(http.StatusMethodNotAllowed)
			return
		}
		atomic.AddInt32(&getCalls, 1)
		w.Header().Set("Content-Type", "video/mp4")
		w.WriteHeader(http.StatusOK)
		chunk := make([]byte, 32<<10)
		for i := 0; i < 256; i++ { // 8 MiB
			if _, err := w.Write(chunk); err != nil {
				return
			}
		}
	}))
	defer openList.Close()

	var bodyRead int64
	restore := stubLoopbackProbeBodyCounter(&bodyRead)
	defer restore()

	repos := directRedirectTestRepo(t)
	if err := repos.Setting.Set(t.Context(), StrmSettingBaseURL, openList.URL); err != nil {
		t.Fatal(err)
	}
	seedCloudSTRMMedia(t, repos, "loop-bytes", openList.URL+"/d/library/SHOW-1001.mp4")

	var proxyCalls int32
	svc := NewStreamService(&config.Config{}, zap.NewNop(), repos, nil).
		SetStrmDirectProxy(func(_ context.Context, w http.ResponseWriter, _ *http.Request, _ *cloud.DirectLink) error {
			atomic.AddInt32(&proxyCalls, 1)
			return nil
		})

	req := httptest.NewRequest(http.MethodGet, "http://nas.local:18080/api/stream/loop-bytes?api_key=jwt123", nil)
	w := httptest.NewRecorder()
	if err := svc.ServeFile(w, req, "loop-bytes"); !errors.Is(err, ErrCloudDirectLinkUnavailable) {
		t.Fatalf("error = %v, want ErrCloudDirectLinkUnavailable", err)
	}
	if got := atomic.LoadInt64(&bodyRead); got != 0 {
		t.Fatalf("upstream body bytes read = %d, want 0 (no media forwarding by default)", got)
	}
	// 反证：探测确实打到上游（HEAD + GET 各一次），8 MiB 就在那个 GET 响应里，
	// 只是 MeBox 一个字节都没读。
	if h, g := atomic.LoadInt32(&headCalls), atomic.LoadInt32(&getCalls); h == 0 || g == 0 {
		t.Fatalf("probe calls head=%d get=%d, want both >= 1 (otherwise this test proves nothing)", h, g)
	}
	if n := atomic.LoadInt32(&proxyCalls); n != 0 {
		t.Fatalf("proxy fallback calls = %d, want 0", n)
	}
	if w.Code != http.StatusBadGateway {
		t.Fatalf("status = %d, want 502", w.Code)
	}
	if n := w.Body.Len(); n > 2048 {
		t.Fatalf("client body = %d bytes, want only the short error message", n)
	}
	// 反证 2：同一个计数器在真的读取时会跳数，确认它不是「根本没接上」的假绿。
	control, err := loopbackProbeClient.Get(openList.URL + "/d/library/SHOW-1001.mp4")
	if err != nil {
		t.Fatalf("control GET: %v", err)
	}
	_, _ = io.Copy(io.Discard, control.Body)
	_ = control.Body.Close()
	if got := atomic.LoadInt64(&bodyRead); got == 0 {
		t.Fatal("counter stayed 0 even on a full read, the instrumentation is not wired")
	}
}

// stubLoopbackProbeBodyCounter 把探测用的 client 换成一个会统计 body 读取字节数
// 的版本，返回恢复函数。
func stubLoopbackProbeBodyCounter(read *int64) func() {
	old := loopbackProbeClient
	loopbackProbeClient = &http.Client{
		Timeout:       old.Timeout,
		Transport:     countingRoundTripper{inner: old.Transport, read: read},
		CheckRedirect: old.CheckRedirect,
	}
	return func() { loopbackProbeClient = old }
}

type countingRoundTripper struct {
	inner http.RoundTripper
	read  *int64
}

func (t countingRoundTripper) RoundTrip(req *http.Request) (*http.Response, error) {
	resp, err := t.inner.RoundTrip(req)
	if resp != nil && resp.Body != nil {
		resp.Body = &countingReadCloser{ReadCloser: resp.Body, read: t.read}
	}
	return resp, err
}

type countingReadCloser struct {
	io.ReadCloser
	read *int64
}

func (c *countingReadCloser) Read(p []byte) (int, error) {
	n, err := c.ReadCloser.Read(p)
	atomic.AddInt64(c.read, int64(n))
	return n, err
}

// 未开启转发时既不代理、也不 302 到回环：502 且响应里不出现任何回环地址。
func TestLoopbackPlaybackNeverLeaksLoopbackWithoutProxy(t *testing.T) {
	openList := httptest.NewServer(http.HandlerFunc(func(http.ResponseWriter, *http.Request) {}))
	base := openList.URL
	openList.Close()

	repos := directRedirectTestRepo(t)
	if err := repos.Setting.Set(t.Context(), StrmSettingBaseURL, base); err != nil {
		t.Fatal(err)
	}
	seedCloudSTRMMedia(t, repos, "loop-rewrite", base+"/d/library/SHOW-1001.mp4?sign=abc")

	svc := NewStreamService(&config.Config{}, zap.NewNop(), repos, nil)
	req := httptest.NewRequest(http.MethodGet, "http://nas.local:18080/api/stream/loop-rewrite?api_key=jwt123", nil)
	w := httptest.NewRecorder()
	if err := svc.ServeFile(w, req, "loop-rewrite"); !errors.Is(err, ErrCloudDirectLinkUnavailable) {
		t.Fatalf("error = %v, want ErrCloudDirectLinkUnavailable", err)
	}
	if w.Code != http.StatusBadGateway {
		t.Fatalf("status = %d, want 502", w.Code)
	}
	if loc := w.Header().Get("Location"); loc != "" {
		t.Fatalf("Location = %q, want no redirect at all", loc)
	}
	for _, leaked := range []string{"localhost", "127.0.0.1", "[::1]", "0.0.0.0"} {
		if strings.Contains(w.Body.String(), leaked) {
			t.Fatalf("body must not leak a loopback host (%s): %q", leaked, w.Body.String())
		}
	}
}

// 正常公网直链：行为必须与改动前一致（原样 302），不能多绕一跳探测。
func TestLoopbackPlaybackKeepsPublicDirectLinkUntouched(t *testing.T) {
	var hits int32
	openList := httptest.NewServer(http.HandlerFunc(func(http.ResponseWriter, *http.Request) {
		atomic.AddInt32(&hits, 1)
	}))
	defer openList.Close()

	const public = "https://cdn.example.test/media/library/show-1001.mkv?sign=1"
	repos := directRedirectTestRepo(t)
	if err := repos.Setting.Set(t.Context(), StrmSettingBaseURL, openList.URL); err != nil {
		t.Fatal(err)
	}
	seedCloudSTRMMedia(t, repos, "public-link", public)

	svc := NewStreamService(&config.Config{}, zap.NewNop(), repos, nil)
	req := httptest.NewRequest(http.MethodGet, "http://nas.local:18080/api/stream/public-link?api_key=jwt123", nil)
	w := httptest.NewRecorder()
	if err := svc.ServeFile(w, req, "public-link"); err != nil {
		t.Fatalf("ServeFile: %v", err)
	}
	if w.Code != http.StatusFound {
		t.Fatalf("status = %d, want 302", w.Code)
	}
	if loc := w.Header().Get("Location"); loc != public {
		t.Fatalf("Location = %q, want the untouched direct link %q", loc, public)
	}
	if n := atomic.LoadInt32(&hits); n != 0 {
		t.Fatalf("public direct link must not be probed, got %d requests", n)
	}
}

// 本服务自己的播放端点不走「回环跟随」：它由 normalizeCloudPlayTarget 相对化，
// 重新指向当前请求 host 才是正确处置。
func TestLoopbackOwnPlaybackEndpointIsNotFollowed(t *testing.T) {
	repos := directRedirectTestRepo(t)
	if err := repos.Setting.Set(t.Context(), StrmSettingBaseURL, "http://localhost:5244"); err != nil {
		t.Fatal(err)
	}
	seedCloudSTRMMedia(t, repos, "own-endpoint", "http://localhost:5244/api/strm/play/openlist/video.mp4?acct=a1&ref=%2Flibrary%2Fshow-1001.mp4")

	svc := NewStreamService(&config.Config{}, zap.NewNop(), repos, nil)
	req := httptest.NewRequest(http.MethodGet, "http://nas.local:18080/api/stream/own-endpoint?api_key=jwt123", nil)
	w := httptest.NewRecorder()
	if err := svc.ServeFile(w, req, "own-endpoint"); err != nil {
		t.Fatalf("ServeFile: %v", err)
	}
	loc := w.Header().Get("Location")
	if !strings.HasPrefix(loc, "http://nas.local:18080/api/strm/play/openlist/video.mp4") {
		t.Fatalf("Location = %q, want the current host with the same playback path", loc)
	}
}

// OpenList 跳到另一个回环地址（不是配置里的端点）：客户端同样连不上，不能下发；
// 默认不转发 → 502，且那个地址一次都不许探测。
func TestLoopbackPlaybackRejectsOtherLoopbackRedirect(t *testing.T) {
	var otherHits int32
	other := httptest.NewServer(http.HandlerFunc(func(http.ResponseWriter, *http.Request) {
		atomic.AddInt32(&otherHits, 1)
	}))
	defer other.Close()

	openList := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Location", other.URL+"/internal/SHOW-1001.mkv")
		w.WriteHeader(http.StatusFound)
	}))
	defer openList.Close()

	repos := directRedirectTestRepo(t)
	if err := repos.Setting.Set(t.Context(), StrmSettingBaseURL, openList.URL); err != nil {
		t.Fatal(err)
	}
	target := openList.URL + "/d/library/SHOW-1001.mkv"
	seedCloudSTRMMedia(t, repos, "loop-other-loopback", target)

	var proxyCalls int32
	svc := NewStreamService(&config.Config{}, zap.NewNop(), repos, nil).
		SetStrmDirectProxy(func(_ context.Context, w http.ResponseWriter, _ *http.Request, _ *cloud.DirectLink) error {
			atomic.AddInt32(&proxyCalls, 1)
			return nil
		})

	req := httptest.NewRequest(http.MethodGet, "http://nas.local:18080/api/stream/loop-other-loopback?api_key=jwt123", nil)
	w := httptest.NewRecorder()
	if err := svc.ServeFile(w, req, "loop-other-loopback"); !errors.Is(err, ErrCloudDirectLinkUnavailable) {
		t.Fatalf("error = %v, want ErrCloudDirectLinkUnavailable", err)
	}
	if w.Code != http.StatusBadGateway {
		t.Fatalf("status = %d, want 502", w.Code)
	}
	if loc := w.Header().Get("Location"); loc != "" {
		t.Fatalf("Location = %q, want no redirect", loc)
	}
	if n := atomic.LoadInt32(&otherHits); n != 0 {
		t.Fatalf("other loopback host must not be probed, got %d requests", n)
	}
	if n := atomic.LoadInt32(&proxyCalls); n != 0 {
		t.Fatalf("proxy fallback must stay off by default, got %d calls", n)
	}
}

func TestLoopbackHostnameClassification(t *testing.T) {
	cases := map[string]bool{
		"localhost":    true,
		"LOCALHOST":    true,
		"127.0.0.1":    true,
		"127.20.30.40": true,
		"::1":          true,
		"0.0.0.0":      true,
		"nas.local":    false,
		// 文档保留段（TEST-NET-1），只用于证明「非回环地址」不被误判。
		"192.0.2.10":  false,
		"cdn.example": false,
		"":            false,
	}
	for host, want := range cases {
		if got := loopbackHostname(host); got != want {
			t.Fatalf("loopbackHostname(%q) = %v, want %v", host, got, want)
		}
	}
}

// ─── 直链短 TTL 缓存 ───────────────────────────────────────────────────────────

// withLoopbackCacheTTL 重置缓存并设置测试用 TTL（0 = 按设置项/默认值）。
func withLoopbackCacheTTL(t *testing.T, ttl time.Duration) {
	t.Helper()
	resetLoopbackDirectLinkCache()
	old := loopbackDirectLinkCacheTTLForTest
	loopbackDirectLinkCacheTTLForTest = ttl
	t.Cleanup(func() {
		loopbackDirectLinkCacheTTLForTest = old
		resetLoopbackDirectLinkCache()
	})
}

// fakeOpenListRedirect 起一个只回 302 的假 OpenList，返回请求计数。
func fakeOpenListRedirect(t *testing.T, location string) (*httptest.Server, *int32) {
	t.Helper()
	var hits int32
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		atomic.AddInt32(&hits, 1)
		w.Header().Set("Location", location)
		w.WriteHeader(http.StatusFound)
	}))
	t.Cleanup(srv.Close)
	return srv, &hits
}

// cdnWithExpiry 造一条带 expires 的 CDN 直链（秒级 Unix 时间戳）。
func cdnWithExpiry(in time.Duration) string {
	return fmt.Sprintf("https://cdn.example.test/media/library/SHOW-1001.mkv?expires=%d&s=***",
		time.Now().Add(in).Unix())
}

// serveAndLocation 走一次 /api/stream 播放，返回状态码与 Location。
func serveAndLocation(t *testing.T, svc *StreamService, mediaID string) (int, string) {
	t.Helper()
	req := httptest.NewRequest(http.MethodGet, "http://nas.local:18080/api/stream/"+mediaID+"?api_key=jwt123", nil)
	req.Header.Set("User-Agent", "RodelPlayer/2.0")
	w := httptest.NewRecorder()
	_ = svc.ServeFile(w, req, mediaID)
	return w.Code, w.Header().Get("Location")
}

func TestLoopbackPlaybackCachesResolvedTargetWithinTTL(t *testing.T) {
	withLoopbackCacheTTL(t, 0) // 按设置默认值（60s）
	cdn := cdnWithExpiry(10 * time.Minute)
	srv, hits := fakeOpenListRedirect(t, cdn)

	repos := directRedirectTestRepo(t)
	if err := repos.Setting.Set(t.Context(), StrmSettingBaseURL, srv.URL); err != nil {
		t.Fatal(err)
	}
	seedCloudSTRMMedia(t, repos, "loop-cache", srv.URL+"/d/library/SHOW-1001.mkv")
	svc := NewStreamService(&config.Config{}, zap.NewNop(), repos, nil)

	for i := 0; i < 2; i++ {
		code, loc := serveAndLocation(t, svc, "loop-cache")
		if code != http.StatusFound {
			t.Fatalf("call %d status = %d, want 302", i+1, code)
		}
		if loc != cdn {
			t.Fatalf("call %d Location = %q, want the CDN link", i+1, loc)
		}
	}
	if n := atomic.LoadInt32(hits); n != 1 {
		t.Fatalf("OpenList HEAD count = %d, want 1 (second call must hit the cache)", n)
	}
}

func TestLoopbackPlaybackRefreshesCacheAfterTTL(t *testing.T) {
	withLoopbackCacheTTL(t, 50*time.Millisecond)
	cdn := cdnWithExpiry(10 * time.Minute)
	srv, hits := fakeOpenListRedirect(t, cdn)

	repos := directRedirectTestRepo(t)
	if err := repos.Setting.Set(t.Context(), StrmSettingBaseURL, srv.URL); err != nil {
		t.Fatal(err)
	}
	seedCloudSTRMMedia(t, repos, "loop-ttl", srv.URL+"/d/library/SHOW-1001.mkv")
	svc := NewStreamService(&config.Config{}, zap.NewNop(), repos, nil)

	if code, _ := serveAndLocation(t, svc, "loop-ttl"); code != http.StatusFound {
		t.Fatalf("first status = %d, want 302", code)
	}
	time.Sleep(80 * time.Millisecond)
	if code, _ := serveAndLocation(t, svc, "loop-ttl"); code != http.StatusFound {
		t.Fatalf("second status = %d, want 302", code)
	}
	if n := atomic.LoadInt32(hits); n != 2 {
		t.Fatalf("OpenList HEAD count = %d, want 2 (cache must expire after TTL)", n)
	}
}

func TestLoopbackPlaybackCacheKeyIgnoresQueryTokens(t *testing.T) {
	withLoopbackCacheTTL(t, 0)
	cdn := cdnWithExpiry(10 * time.Minute)
	srv, hits := fakeOpenListRedirect(t, cdn)

	repos := directRedirectTestRepo(t)
	if err := repos.Setting.Set(t.Context(), StrmSettingBaseURL, srv.URL); err != nil {
		t.Fatal(err)
	}
	// 同一条路径、只差签名参数：必须落到同一条缓存。
	seedCloudSTRMMedia(t, repos, "loop-sign-a", srv.URL+"/d/library/SHOW-1001.mkv?sign=aaa")
	seedCloudSTRMMedia(t, repos, "loop-sign-b", srv.URL+"/d/library/SHOW-1001.mkv?token=bbb")
	svc := NewStreamService(&config.Config{}, zap.NewNop(), repos, nil)

	for _, id := range []string{"loop-sign-a", "loop-sign-b"} {
		code, loc := serveAndLocation(t, svc, id)
		if code != http.StatusFound || loc != cdn {
			t.Fatalf("%s -> %d %q, want 302 to the CDN link", id, code, loc)
		}
	}
	if n := atomic.LoadInt32(hits); n != 1 {
		t.Fatalf("OpenList HEAD count = %d, want 1 (query tokens must not change the key)", n)
	}
}

// TestLoopbackPlaybackCacheSeparatesUserAgents 守住 UA 指纹：同一个回环目标
// 对不同播放器可能换出不同 CDN 直链，不能共用一条缓存。
func TestLoopbackPlaybackCacheSeparatesUserAgents(t *testing.T) {
	withLoopbackCacheTTL(t, 0)
	var hits int32
	cdnA := cdnWithExpiry(10 * time.Minute)
	cdnB := strings.Replace(cdnA, "SHOW-1001", "SHOW-1001-ios", 1)
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		atomic.AddInt32(&hits, 1)
		loc := cdnA
		if strings.Contains(r.Header.Get("User-Agent"), "iOS") {
			loc = cdnB
		}
		w.Header().Set("Location", loc)
		w.WriteHeader(http.StatusFound)
	}))
	t.Cleanup(srv.Close)

	repos := directRedirectTestRepo(t)
	if err := repos.Setting.Set(t.Context(), StrmSettingBaseURL, srv.URL); err != nil {
		t.Fatal(err)
	}
	seedCloudSTRMMedia(t, repos, "loop-ua", srv.URL+"/d/library/SHOW-1001.mkv")
	svc := NewStreamService(&config.Config{}, zap.NewNop(), repos, nil)

	serve := func(ua string) string {
		t.Helper()
		req := httptest.NewRequest(http.MethodGet, "http://nas.local:18080/api/stream/loop-ua?api_key=jwt123", nil)
		req.Header.Set("User-Agent", ua)
		w := httptest.NewRecorder()
		_ = svc.ServeFile(w, req, "loop-ua")
		if w.Code != http.StatusFound {
			t.Fatalf("%s status = %d", ua, w.Code)
		}
		return w.Header().Get("Location")
	}
	if got := serve("AndroidPlayer/1.0"); got != cdnA {
		t.Fatalf("android location = %q, want %q", got, cdnA)
	}
	if got := serve("iOSPlayer/1.0"); got != cdnB {
		t.Fatalf("ios location = %q, want %q", got, cdnB)
	}
	if n := atomic.LoadInt32(&hits); n != 2 {
		t.Fatalf("OpenList HEAD count = %d, want 2 (UA must be part of cache key)", n)
	}
}

func TestGuardLoopbackRedirectRejectsProtocolRelative(t *testing.T) {
	if _, ok := guardLoopbackRedirect("//127.0.0.1:5244/d/library/SHOW-1001.mkv"); ok {
		t.Fatal("protocol-relative loopback target must be rejected")
	}
	if _, ok := guardLoopbackRedirect("//cdn.example.test/media/a.mkv"); !ok {
		t.Fatal("protocol-relative public target should be allowed")
	}
}

func TestLoopbackPlaybackSkipsCacheWhenTTLZero(t *testing.T) {
	withLoopbackCacheTTL(t, 0)
	cdn := cdnWithExpiry(10 * time.Minute)
	srv, hits := fakeOpenListRedirect(t, cdn)

	repos := directRedirectTestRepo(t)
	if err := repos.Setting.Set(t.Context(), StrmSettingBaseURL, srv.URL); err != nil {
		t.Fatal(err)
	}
	if err := repos.Setting.Set(t.Context(), StrmSettingDirectLinkCacheTTL, "0"); err != nil {
		t.Fatal(err)
	}
	seedCloudSTRMMedia(t, repos, "loop-ttl-zero", srv.URL+"/d/library/SHOW-1001.mkv")
	svc := NewStreamService(&config.Config{}, zap.NewNop(), repos, nil)

	for i := 0; i < 2; i++ {
		if code, _ := serveAndLocation(t, svc, "loop-ttl-zero"); code != http.StatusFound {
			t.Fatalf("call %d status = %d, want 302", i+1, code)
		}
	}
	if n := atomic.LoadInt32(hits); n != 2 {
		t.Fatalf("OpenList HEAD count = %d, want 2 (ttl=0 disables the cache)", n)
	}
}

// CDN 直链自己只剩 20 秒：即使 TTL 没过期也必须重新换链，绝不把快过期的链
// 发给客户端。
func TestLoopbackCacheNearExpiryTriggersRefresh(t *testing.T) {
	withLoopbackCacheTTL(t, 0)
	cdn := cdnWithExpiry(20 * time.Second)
	srv, hits := fakeOpenListRedirect(t, cdn)

	repos := directRedirectTestRepo(t)
	if err := repos.Setting.Set(t.Context(), StrmSettingBaseURL, srv.URL); err != nil {
		t.Fatal(err)
	}
	seedCloudSTRMMedia(t, repos, "loop-near-expiry", srv.URL+"/d/library/SHOW-1001.mkv")
	svc := NewStreamService(&config.Config{}, zap.NewNop(), repos, nil)

	for i := 0; i < 2; i++ {
		if code, loc := serveAndLocation(t, svc, "loop-near-expiry"); code != http.StatusFound || loc != cdn {
			t.Fatalf("call %d -> %d %q, want 302 to the CDN link", i+1, code, loc)
		}
	}
	if n := atomic.LoadInt32(hits); n != 2 {
		t.Fatalf("OpenList HEAD count = %d, want 2 (near-expiry links must not be served from cache)", n)
	}
}

// 有效期还很长（10 分钟）→ 正常命中缓存。
func TestLoopbackCacheHitsWhenExpiryFarOut(t *testing.T) {
	withLoopbackCacheTTL(t, 0)
	cdn := cdnWithExpiry(10 * time.Minute)
	srv, hits := fakeOpenListRedirect(t, cdn)

	repos := directRedirectTestRepo(t)
	if err := repos.Setting.Set(t.Context(), StrmSettingBaseURL, srv.URL); err != nil {
		t.Fatal(err)
	}
	seedCloudSTRMMedia(t, repos, "loop-far-expiry", srv.URL+"/d/library/SHOW-1001.mkv")
	svc := NewStreamService(&config.Config{}, zap.NewNop(), repos, nil)

	for i := 0; i < 2; i++ {
		if code, loc := serveAndLocation(t, svc, "loop-far-expiry"); code != http.StatusFound || loc != cdn {
			t.Fatalf("call %d -> %d %q, want 302 to the CDN link", i+1, code, loc)
		}
	}
	if n := atomic.LoadInt32(hits); n != 1 {
		t.Fatalf("OpenList HEAD count = %d, want 1 (far-out expiry stays cached)", n)
	}
}

// 没有时间参数：只按 TTL 判，TTL 内命中。
func TestLoopbackCacheWithoutExpiryUsesTTLOnly(t *testing.T) {
	withLoopbackCacheTTL(t, 0)
	const cdn = "https://cdn.example.test/media/library/show-1001.mkv?s=***"
	srv, hits := fakeOpenListRedirect(t, cdn)

	repos := directRedirectTestRepo(t)
	if err := repos.Setting.Set(t.Context(), StrmSettingBaseURL, srv.URL); err != nil {
		t.Fatal(err)
	}
	seedCloudSTRMMedia(t, repos, "loop-no-expiry", srv.URL+"/d/library/show-1001.mkv")
	svc := NewStreamService(&config.Config{}, zap.NewNop(), repos, nil)

	for i := 0; i < 2; i++ {
		if code, loc := serveAndLocation(t, svc, "loop-no-expiry"); code != http.StatusFound || loc != cdn {
			t.Fatalf("call %d -> %d %q, want 302 to the CDN link", i+1, code, loc)
		}
	}
	if n := atomic.LoadInt32(hits); n != 1 {
		t.Fatalf("OpenList HEAD count = %d, want 1 (no expiry -> TTL governs)", n)
	}
}

// /emby 层的一跳直连：拿到 CDN 直链就直接给客户端，不再绕 /api/stream。
func TestLoopbackEmbyStreamRedirectsStraightToCDN(t *testing.T) {
	withLoopbackCacheTTL(t, 0)
	cdn := cdnWithExpiry(10 * time.Minute)
	srv, hits := fakeOpenListRedirect(t, cdn)

	repos := directRedirectTestRepo(t)
	if err := repos.Setting.Set(t.Context(), StrmSettingBaseURL, srv.URL); err != nil {
		t.Fatal(err)
	}
	seedCloudSTRMMedia(t, repos, "loop-emby", srv.URL+"/d/library/SHOW-1001.mkv")
	svc := NewStreamService(&config.Config{}, zap.NewNop(), repos, nil)

	direct := svc.ResolveLoopbackDirectURL(t.Context(), "loop-emby", "Razer/1.0")
	if direct != cdn {
		t.Fatalf("direct = %q, want the CDN link (handler 302s straight to it)", direct)
	}
	if strings.HasPrefix(direct, "/api/stream/") {
		t.Fatalf("direct = %q must not fall back to the /api/stream hop", direct)
	}
	// 第二次同样只换一次链：这条路径也吃缓存。
	if again := svc.ResolveLoopbackDirectURL(t.Context(), "loop-emby", "Razer/1.0"); again != cdn {
		t.Fatalf("second direct = %q, want the cached CDN link", again)
	}
	if n := atomic.LoadInt32(hits); n != 1 {
		t.Fatalf("OpenList HEAD count = %d, want 1", n)
	}
}

// 默认值：实测 CDN 直链自身有效期 7 天（`t` = 请求时刻 + 168h），而现场换链平均
// 406ms 是起播慢的主因，所以默认缓存 30 分钟；上限放宽到 24 小时，0 表示关闭。
func TestLoopbackDefaultTTLIsThirtyMinutes(t *testing.T) {
	withLoopbackCacheTTL(t, 0)
	repos := directRedirectTestRepo(t)

	if got := loopbackDirectLinkCacheTTL(t.Context(), repos); got != 30*time.Minute {
		t.Fatalf("default ttl = %v, want 30m", got)
	}
	if err := repos.Setting.Set(t.Context(), StrmSettingDirectLinkCacheTTL, "0"); err != nil {
		t.Fatal(err)
	}
	if got := loopbackDirectLinkCacheTTL(t.Context(), repos); got != 0 {
		t.Fatalf("ttl=0 -> %v, want 0 (cache disabled)", got)
	}
}

// 超过上限的配置被夹到 24 小时。
func TestLoopbackTTLClampedToMax(t *testing.T) {
	withLoopbackCacheTTL(t, 0)
	repos := directRedirectTestRepo(t)
	if err := repos.Setting.Set(t.Context(), StrmSettingDirectLinkCacheTTL, "999999999"); err != nil {
		t.Fatal(err)
	}
	if got := loopbackDirectLinkCacheTTL(t.Context(), repos); got != 24*time.Hour {
		t.Fatalf("ttl = %v, want the 24h cap", got)
	}
}

// PlaybackInfo 的预热必须真的把直链写进缓存：预热之后 /stream 只应该再看到缓存
// 命中，假 OpenList 总共只收到 1 次 HEAD（来自预热）。
func TestLoopbackPrewarmFillsDirectLinkCache(t *testing.T) {
	withLoopbackCacheTTL(t, 0)
	cdn := cdnWithExpiry(10 * time.Minute)
	srv, hits := fakeOpenListRedirect(t, cdn)

	repos := directRedirectTestRepo(t)
	if err := repos.Setting.Set(t.Context(), StrmSettingBaseURL, srv.URL); err != nil {
		t.Fatal(err)
	}
	seedCloudSTRMMedia(t, repos, "loop-prewarm", srv.URL+"/d/library/SHOW-1001.mkv")
	svc := NewStreamService(&config.Config{}, zap.NewNop(), repos, nil)

	// 模拟 embyPrewarmPlaybackTargets 的后台 goroutine。
	m, err := repos.Media.FindByID(t.Context(), "loop-prewarm")
	if err != nil || m == nil {
		t.Fatalf("load media: %v", err)
	}
	if !svc.PrewarmLoopbackDirectURL(t.Context(), m, "RodelPlayer/2.0") {
		t.Fatal("prewarm returned false, want the loopback target resolved")
	}
	if n := atomic.LoadInt32(hits); n != 1 {
		t.Fatalf("HEAD after prewarm = %d, want 1", n)
	}

	// 播放请求必须命中缓存：不再打 OpenList，直接 302 到同一条 CDN 直链。
	code, loc := serveAndLocation(t, svc, "loop-prewarm")
	if code != http.StatusFound || loc != cdn {
		t.Fatalf("stream -> %d %q, want 302 to the prewarmed CDN link", code, loc)
	}
	if n := atomic.LoadInt32(hits); n != 1 {
		t.Fatalf("HEAD after playback = %d, want 1 total (prewarm result must be reused)", n)
	}
}

// 回环别名互认：配置里写 localhost:5244、.strm 里写 127.0.0.1:5244，必须认成同一个
// 端点（生产库有 272 条是这种写法）；并且发给 OpenList 的请求要规范化成配置里的
// host，而不是别名。
func TestLoopbackPlaybackMatchesLoopbackAliasesByPort(t *testing.T) {
	withLoopbackCacheTTL(t, 0)
	var hits int32
	var seenHost string
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		atomic.AddInt32(&hits, 1)
		seenHost = r.Host
		w.Header().Set("Location", cdnWithExpiry(10*time.Minute))
		w.WriteHeader(http.StatusFound)
	}))
	defer srv.Close()
	port, err := url.Parse(srv.URL)
	if err != nil {
		t.Fatal(err)
	}

	repos := directRedirectTestRepo(t)
	if err := repos.Setting.Set(t.Context(), StrmSettingBaseURL, "http://localhost:"+port.Port()); err != nil {
		t.Fatal(err)
	}
	// 目标用别名 127.0.0.1 写，配置用 localhost —— 端口相同即同一个端点。
	seedCloudSTRMMedia(t, repos, "loop-alias", "http://127.0.0.1:"+port.Port()+"/d/library/SHOW-1001.mp4")
	svc := NewStreamService(&config.Config{}, zap.NewNop(), repos, nil)

	code, loc := serveAndLocation(t, svc, "loop-alias")
	if code != http.StatusFound {
		t.Fatalf("status = %d, want 302 (alias must be treated as the same endpoint)", code)
	}
	if !strings.HasPrefix(loc, "https://cdn.example.test/") {
		t.Fatalf("Location = %q, want the CDN link", loc)
	}
	if n := atomic.LoadInt32(&hits); n != 1 {
		t.Fatalf("OpenList HEAD count = %d, want 1", n)
	}
	if seenHost != "localhost:"+port.Port() {
		t.Fatalf("OpenList saw Host %q, want the configured endpoint host%q", seenHost, "localhost:"+port.Port())
	}
}

// 端口不在配置集合里就不是「本机端点」：既不跟随后台，也绝不把回环地址下发。
func TestLoopbackPlaybackDifferentPortIsNotInternal(t *testing.T) {
	withLoopbackCacheTTL(t, 0)
	var otherHits int32
	other := httptest.NewServer(http.HandlerFunc(func(http.ResponseWriter, *http.Request) {
		atomic.AddInt32(&otherHits, 1)
	}))
	defer other.Close()

	openList, _ := fakeOpenListRedirect(t, cdnWithExpiry(10*time.Minute))
	repos := directRedirectTestRepo(t)
	if err := repos.Setting.Set(t.Context(), StrmSettingBaseURL, openList.URL); err != nil {
		t.Fatal(err)
	}
	target := other.URL + "/d/library/SHOW-1001.mp4"
	seedCloudSTRMMedia(t, repos, "loop-other-port", target)
	svc := NewStreamService(&config.Config{}, zap.NewNop(), repos, nil)

	code, loc := serveAndLocation(t, svc, "loop-other-port")
	if n := atomic.LoadInt32(&otherHits); n != 0 {
		t.Fatalf("other-port server got %d requests, want 0 (port not in configured endpoints)", n)
	}
	if code != http.StatusBadGateway {
		t.Fatalf("status = %d, want 502 (never hand a loopback address to the client)", code)
	}
	if loc != "" {
		t.Fatalf("Location = %q, want none", loc)
	}
}

// 跟随失败 + 默认（不代理）：502，且日志字段能让人一眼看出是「换链失败、不是配置错」。
func TestLoopbackPlaybackReturns502WhenFollowFailsAndProxyDisabled(t *testing.T) {
	withLoopbackCacheTTL(t, 0)
	openList := httptest.NewServer(http.HandlerFunc(func(http.ResponseWriter, *http.Request) {}))
	base := openList.URL
	openList.Close()

	repos := directRedirectTestRepo(t)
	if err := repos.Setting.Set(t.Context(), StrmSettingBaseURL, base); err != nil {
		t.Fatal(err)
	}
	target := base + "/d/library/SHOW-1001.mp4?sign=abc"
	seedCloudSTRMMedia(t, repos, "loop-502", target)

	core, logs := observer.New(zapcore.DebugLevel)
	var proxyCalls int32
	svc := NewStreamService(&config.Config{}, zap.New(core), repos, nil).
		SetStrmDirectProxy(func(context.Context, http.ResponseWriter, *http.Request, *cloud.DirectLink) error {
			atomic.AddInt32(&proxyCalls, 1)
			return nil
		})

	code, loc := serveAndLocation(t, svc, "loop-502")
	if code != http.StatusBadGateway {
		t.Fatalf("status = %d, want 502", code)
	}
	if loc != "" {
		t.Fatalf("Location = %q, want none", loc)
	}
	if n := atomic.LoadInt32(&proxyCalls); n != 0 {
		t.Fatalf("proxy calls = %d, want 0 (fallback disabled by default)", n)
	}
	entries := logs.FilterMessage("strm redirect unavailable").All()
	if len(entries) != 1 {
		t.Fatalf("warn entries = %d, want 1", len(entries))
	}
	fields := entries[0].ContextMap()
	if fields["reason"] != "follow_failed" {
		t.Fatalf("reason = %v, want follow_failed", fields["reason"])
	}
	if fields["proxy_fallback"] != "disabled" {
		t.Fatalf("proxy_fallback = %v, want disabled", fields["proxy_fallback"])
	}
	if target, _ := fields["target"].(string); strings.Contains(target, "?") || strings.Contains(target, "sign") {
		t.Fatalf("log target = %q, must not carry the query/signature", target)
	}
}

// 换不到直链时 /emby 层必须保持原样（仍 302 到 /api/stream/:id），错误与代理
// 开关都留给下游决定：这里返回空，下游才会给 502。
func TestLoopbackEmbyStreamFallsBackToAPIStreamOnResolveFailure(t *testing.T) {
	withLoopbackCacheTTL(t, 0)
	openList := httptest.NewServer(http.HandlerFunc(func(http.ResponseWriter, *http.Request) {}))
	base := openList.URL
	openList.Close()

	repos := directRedirectTestRepo(t)
	if err := repos.Setting.Set(t.Context(), StrmSettingBaseURL, base); err != nil {
		t.Fatal(err)
	}
	seedCloudSTRMMedia(t, repos, "loop-emby-fail", base+"/d/library/SHOW-1001.mkv")
	svc := NewStreamService(&config.Config{}, zap.NewNop(), repos, nil)

	if direct := svc.ResolveLoopbackDirectURL(t.Context(), "loop-emby-fail", "Razer/1.0"); direct != "" {
		t.Fatalf("direct = %q, want empty so the handler keeps the /api/stream/:id hop", direct)
	}
	// 下游仍是明确的 502，而不是把「换不到链」变成 302 到 /api/stream 的死循环。
	code, loc := serveAndLocation(t, svc, "loop-emby-fail")
	if code != http.StatusBadGateway {
		t.Fatalf("downstream status = %d, want 502", code)
	}
	if loc != "" {
		t.Fatalf("downstream Location = %q, want none", loc)
	}
}
