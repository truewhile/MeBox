package netx

// 本文件只测 Resolver 的 DoH 解析、缓存与并发去重，
// 用一个本机 httptest 假 DoH 服务，不依赖外网与真实 DNS。

import (
	"context"
	"net/http"
	"net/http/httptest"
	"sync/atomic"
	"testing"
	"time"
)

// newFakeDoH 起一个假 DoH 服务，返回固定 JSON，并统计被请求次数。
func newFakeDoH(t *testing.T, body string) (*httptest.Server, *atomic.Int32) {
	t.Helper()
	var hits atomic.Int32
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		hits.Add(1)
		if got := r.URL.Query().Get("name"); got == "" {
			t.Errorf("DoH 请求缺少 name 参数")
		}
		if got := r.URL.Query().Get("type"); got != "A" {
			t.Errorf("DoH 请求 type = %q，期望 A", got)
		}
		w.Header().Set("Content-Type", "application/dns-json")
		_, _ = w.Write([]byte(body))
	}))
	t.Cleanup(srv.Close)
	return srv, &hits
}

// newTestResolver 返回指向假 DoH 的 Resolver。
func newTestResolver(t *testing.T, endpoint string) *Resolver {
	t.Helper()
	r := NewDoHResolver()
	r.endpoint = endpoint
	r.client = &http.Client{Timeout: time.Second}
	return r
}

func TestResolverParsesDoHAnswer(t *testing.T) {
	body := `{"Status":0,"Answer":[
		{"name":"api.themoviedb.org.","type":5,"data":"edge.example."},
		{"name":"api.themoviedb.org.","type":1,"data":"203.0.113.10"},
		{"name":"api.themoviedb.org.","type":28,"data":"2001:db8::1"},
		{"name":"api.themoviedb.org.","type":1,"data":"203.0.113.11"}
	]}`
	srv, _ := newFakeDoH(t, body)
	r := newTestResolver(t, srv.URL)

	ips, err := r.Resolve(context.Background(), "API.TheMovieDB.org.")
	if err != nil {
		t.Fatalf("解析失败: %v", err)
	}
	if len(ips) != 2 || ips[0].String() != "203.0.113.10" || ips[1].String() != "203.0.113.11" {
		t.Fatalf("解析结果不符: %v", ips)
	}
}

func TestResolverCacheAvoidsSecondDoHRequest(t *testing.T) {
	body := `{"Status":0,"Answer":[{"type":1,"data":"203.0.113.20"}]}`
	srv, hits := newFakeDoH(t, body)
	r := newTestResolver(t, srv.URL)

	for i := 0; i < 3; i++ {
		ips, err := r.Resolve(context.Background(), "api.themoviedb.org")
		if err != nil {
			t.Fatalf("第 %d 次解析失败: %v", i+1, err)
		}
		if len(ips) != 1 || ips[0].String() != "203.0.113.20" {
			t.Fatalf("第 %d 次解析结果不符: %v", i+1, ips)
		}
	}
	if got := hits.Load(); got != 1 {
		t.Fatalf("缓存未生效：DoH 被请求 %d 次，期望 1 次", got)
	}
}

// DoH 失败必须返回错误（是否兜底由候选池决定），不能假装成功。
func TestResolverReturnsErrorWhenDoHUnavailable(t *testing.T) {
	srv := httptest.NewServer(http.HandlerFunc(func(http.ResponseWriter, *http.Request) {}))
	endpoint := srv.URL
	srv.Close()

	r := newTestResolver(t, endpoint)
	r.client.Timeout = 300 * time.Millisecond

	if _, err := r.Resolve(context.Background(), "api.themoviedb.org"); err == nil {
		t.Fatalf("DoH 不可用时必须返回错误")
	}
}

func TestResolverRejectsNonZeroStatus(t *testing.T) {
	srv, _ := newFakeDoH(t, `{"Status":3,"Answer":[]}`)
	r := newTestResolver(t, srv.URL)

	if _, err := r.Resolve(context.Background(), "api.tmdb.org"); err == nil {
		t.Fatalf("DNS 状态码非 0 时必须返回错误")
	}
}

// 单飞：多个 goroutine 同时解析同一域名，DoH 只应被请求一次。
func TestResolverSingleflight(t *testing.T) {
	srv, hits := newFakeDoH(t, `{"Status":0,"Answer":[{"type":1,"data":"203.0.113.30"}]}`)
	r := newTestResolver(t, srv.URL)

	errs := make(chan error, 8)
	for i := 0; i < 8; i++ {
		go func() {
			_, err := r.Resolve(context.Background(), "api.themoviedb.org")
			errs <- err
		}()
	}
	for i := 0; i < 8; i++ {
		if err := <-errs; err != nil {
			t.Fatalf("并发解析失败: %v", err)
		}
	}
	if got := hits.Load(); got != 1 {
		t.Fatalf("单飞未生效：DoH 被请求 %d 次，期望 1 次", got)
	}
}

// 静态表本身必须能解析出 IP，否则最关键的一路候选就是空的。
func TestStaticTableIsUsable(t *testing.T) {
	for _, host := range TMDbHosts {
		ips := staticTMDbIPs[host]
		if len(ips) == 0 {
			t.Fatalf("静态表缺少 %s", host)
		}
		for _, ip := range ips {
			if ip.To4() == nil {
				t.Fatalf("%s 的静态 IP %v 不是 IPv4", host, ip)
			}
		}
	}
}
