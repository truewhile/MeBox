package netx

// 候选池测试：核心是「DoH 给的 IP 不可信，必须自证」。
// 全部用假 DoH + 假 probe，不依赖外网。

import (
	"context"
	"net"
	"net/http"
	"net/http/httptest"
	"testing"
	"time"
)

// withStatic 临时替换某个域名的静态表，测试结束恢复。
func withStatic(t *testing.T, host string, ips ...net.IP) {
	t.Helper()
	old := staticTMDbIPs[host]
	staticTMDbIPs[host] = ips
	t.Cleanup(func() { staticTMDbIPs[host] = old })
}

func ipSet(ips ...string) map[string]bool {
	set := make(map[string]bool, len(ips))
	for _, ip := range ips {
		set[ip] = true
	}
	return set
}

// fakeProbe 只放行 allow 里的 IP。
func fakeProbe(allow map[string]bool) func(context.Context, string, net.IP) error {
	return func(_ context.Context, _ string, ip net.IP) error {
		if allow[ip.String()] {
			return nil
		}
		return net.ErrClosed
	}
}

func TestPoolSelfVerificationRejectsDoSHPoison(t *testing.T) {
	// DoH 返回假 IP（模拟 aliyun 返回 Twitter 段），自证失败；静态表里的 IP 才是真的。
	withStatic(t, "api.themoviedb.org", net.IPv4(198, 51, 100, 9))
	srv, _ := newFakeDoH(t, `{"Status":0,"Answer":[{"type":1,"data":"199.59.148.229"}]}`)

	resolver := newTestResolver(t, srv.URL)
	pool := NewIPPool(resolver)
	pool.probe = fakeProbe(ipSet("198.51.100.9"))

	ips := pool.Verified(context.Background(), "api.themoviedb.org")
	if len(ips) != 1 || ips[0].String() != "198.51.100.9" {
		t.Fatalf("中毒 DoH 结果必须被丢弃，只留自证通过的静态 IP，实得: %v", ips)
	}
}

func TestPoolSkipsUnusableCandidate(t *testing.T) {
	withStatic(t, "api.themoviedb.org")
	srv, _ := newFakeDoH(t, `{"Status":0,"Answer":[
		{"type":1,"data":"203.0.113.40"},
		{"type":1,"data":"203.0.113.41"}
	]}`)

	pool := NewIPPool(newTestResolver(t, srv.URL))
	pool.probe = fakeProbe(ipSet("203.0.113.41"))

	ips := pool.Verified(context.Background(), "api.themoviedb.org")
	if len(ips) != 1 || ips[0].String() != "203.0.113.41" {
		t.Fatalf("坏 IP 应被跳过，实得: %v", ips)
	}
}

func TestPoolEnvIPsTakePriority(t *testing.T) {
	withStatic(t, "api.themoviedb.org", net.IPv4(198, 51, 100, 9))
	srv, _ := newFakeDoH(t, `{"Status":0,"Answer":[{"type":1,"data":"203.0.113.60"}]}`)
	t.Setenv("MEBOX_TMDB_IPS", " 198.51.100.77 , 127.0.0.1 ")

	pool := NewIPPool(newTestResolver(t, srv.URL))
	pool.probe = fakeProbe(ipSet("198.51.100.77"))

	candidates := pool.Candidates(context.Background(), "api.themoviedb.org")
	if len(candidates) == 0 || candidates[0].String() != "198.51.100.77" {
		t.Fatalf("环境变量必须排在最前，实得: %v", candidates)
	}
	ips := pool.Verified(context.Background(), "api.themoviedb.org")
	if len(ips) != 1 || ips[0].String() != "198.51.100.77" {
		t.Fatalf("环境变量钉的 IP 应覆盖其他候选，实得: %v", ips)
	}
}

func TestPoolCooldownAfterFailure(t *testing.T) {
	withStatic(t, "api.themoviedb.org")
	srv, _ := newFakeDoH(t, `{"Status":0,"Answer":[
		{"type":1,"data":"203.0.113.70"},
		{"type":1,"data":"203.0.113.71"}
	]}`)
	pool := NewIPPool(newTestResolver(t, srv.URL))
	pool.probe = fakeProbe(ipSet("203.0.113.70", "203.0.113.71"))

	ips := pool.Verified(context.Background(), "api.themoviedb.org")
	if len(ips) != 2 {
		t.Fatalf("两个 IP 都应通过自证，实得: %v", ips)
	}
	var bad net.IP
	for _, ip := range ips {
		if ip.String() == "203.0.113.70" {
			bad = ip
		}
	}
	pool.MarkFailure("api.themoviedb.org", bad)

	again := pool.Verified(context.Background(), "api.themoviedb.org")
	if len(again) != 1 || again[0].String() != "203.0.113.71" {
		t.Fatalf("失败的 IP 应进入冷却期，实得: %v", again)
	}
}

func TestPoolReturnsNilWhenNothingPasses(t *testing.T) {
	withStatic(t, "api.themoviedb.org")
	srv, _ := newFakeDoH(t, `{"Status":0,"Answer":[{"type":1,"data":"203.0.113.80"}]}`)
	pool := NewIPPool(newTestResolver(t, srv.URL))
	pool.probe = fakeProbe(ipSet())

	if ips := pool.Verified(context.Background(), "api.themoviedb.org"); len(ips) != 0 {
		t.Fatalf("没有任何候选通过自证时应返回空，实得: %v", ips)
	}
}

func TestPoolFreshVerificationKeepsCandidatePriority(t *testing.T) {
	withStatic(t, "api.themoviedb.org", net.IPv4(198, 51, 100, 9), net.IPv4(198, 51, 100, 10))
	t.Setenv("MEBOX_TMDB_IPS", "198.51.100.77")

	// DoH 不可用，候选只剩环境变量 + 静态表，顺序可预期。
	srv := httptest.NewServer(http.HandlerFunc(func(http.ResponseWriter, *http.Request) {}))
	endpoint := srv.URL
	srv.Close()
	resolver := newTestResolver(t, endpoint)
	resolver.client.Timeout = 200 * time.Millisecond

	pool := NewIPPool(resolver)
	pool.probe = fakeProbe(ipSet("198.51.100.77", "198.51.100.9", "198.51.100.10"))

	for i := 0; i < 5; i++ {
		pool2 := NewIPPool(resolver)
		pool2.probe = pool.probe
		ips := pool2.Verified(context.Background(), "api.themoviedb.org")
		if len(ips) != 3 {
			t.Fatalf("三个候选都应通过自证，实得: %v", ips)
		}
		if ips[0].String() != "198.51.100.77" || ips[1].String() != "198.51.100.9" || ips[2].String() != "198.51.100.10" {
			t.Fatalf("同一轮自证应按候选优先级排序，实得: %v", ips)
		}
	}
}

func TestPoolVerifiedCacheTTL(t *testing.T) {
	withStatic(t, "api.themoviedb.org")
	srv, _ := newFakeDoH(t, `{"Status":0,"Answer":[{"type":1,"data":"203.0.113.90"}]}`)
	pool := NewIPPool(newTestResolver(t, srv.URL))
	pool.probe = fakeProbe(ipSet("203.0.113.90"))

	now := time.Now()
	pool.now = func() time.Time { return now }
	pool.Verified(context.Background(), "api.themoviedb.org")

	// 30 分钟内直接命中缓存，不再自证。
	pool.probe = fakeProbe(ipSet())
	if ips := pool.Verified(context.Background(), "api.themoviedb.org"); len(ips) != 1 {
		t.Fatalf("缓存期内应命中，实得: %v", ips)
	}
	// 超过 30 分钟后重新自证，此时 probe 全拒 → 空。
	now = now.Add(verifiedTTL + time.Minute)
	if ips := pool.Verified(context.Background(), "api.themoviedb.org"); len(ips) != 0 {
		t.Fatalf("缓存过期后应重新自证，实得: %v", ips)
	}
}
