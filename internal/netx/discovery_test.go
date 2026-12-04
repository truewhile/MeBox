package netx

// 发现流程的单测：网段解析、抽样上限、只留自证通过者、按延迟排序、
// 以及候选优先级（env > 落库名单 > 静态表）。全部用 httptest 假网段 +
// 假探针，不打真 AWS / TMDb。

import (
	"context"
	"errors"
	"net"
	"net/http"
	"net/http/httptest"
	"testing"
	"time"
)

// testRangesJSON 覆盖三种情况：CLOUDFRONT IPv4（要留）、别的 service（要丢）、
// CLOUDFRONT IPv6（要丢）。
const testRangesJSON = `{"prefixes":[
	{"ip_prefix":"203.0.113.0/24","service":"CLOUDFRONT"},
	{"ip_prefix":"198.51.100.0/24","service":"CLOUDFRONT"},
	{"ip_prefix":"10.0.0.0/24","service":"AMAZON"},
	{"ip_prefix":"2600:1f00::/24","service":"CLOUDFRONT"}
]}`

// newFakeRanges 起一个假网段服务；status != 200 时模拟拉取失败。
func newFakeRanges(t *testing.T, body string, status int) *httptest.Server {
	t.Helper()
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
		w.WriteHeader(status)
		_, _ = w.Write([]byte(body))
	}))
	t.Cleanup(srv.Close)
	return srv
}

// newDiscoverPool 构造一个只走假网段 + 假探针的池子。
func newDiscoverPool(t *testing.T, rangesURL string, probe func(ctx context.Context, host string, ip net.IP) error) *IPPool {
	t.Helper()
	pool := NewIPPool(nil)
	pool.SetHooks(Hooks{RangesURL: rangesURL, Probe: probe})
	return pool
}

func TestDiscoverParsesCloudFrontPrefixes(t *testing.T) {
	prefixes, err := parseCloudFrontIPv4([]byte(testRangesJSON))
	if err != nil {
		t.Fatalf("解析网段失败: %v", err)
	}
	if len(prefixes) != 2 {
		t.Fatalf("只应保留 2 个 CLOUDFRONT IPv4 前缀，实得 %d: %v", len(prefixes), prefixes)
	}
	if prefixes[0].String() != "203.0.113.0/24" || prefixes[1].String() != "198.51.100.0/24" {
		t.Fatalf("前缀内容不符: %v", prefixes)
	}
}

func TestDiscoverSampleLimitsPerPrefixAndTotal(t *testing.T) {
	var prefixes []*net.IPNet
	for _, cidr := range []string{
		"203.0.113.0/24", "198.51.100.0/24", "192.0.2.0/24", "198.18.0.0/24", "198.19.0.0/24",
	} {
		_, network, err := net.ParseCIDR(cidr)
		if err != nil {
			t.Fatalf("测试前缀非法 %s: %v", cidr, err)
		}
		prefixes = append(prefixes, network)
	}

	// 5 个前缀 × 每前缀最多 2 个 = 10。
	all := samplePrefixAddresses(prefixes, 20)
	if len(all) != 10 {
		t.Fatalf("每个前缀最多抽 2 个，总数应为 10，实得 %d: %v", len(all), all)
	}
	perPrefix := map[string]int{}
	for _, ip := range all {
		perPrefix[ip.Mask(net.CIDRMask(24, 32)).String()]++
	}
	for network, count := range perPrefix {
		if count > discoverMaxPerPrefix {
			t.Fatalf("前缀 %s 抽了 %d 个，超过上限 %d", network, count, discoverMaxPerPrefix)
		}
	}

	// 总数受 sample 限制。
	if limited := samplePrefixAddresses(prefixes, 3); len(limited) != 3 {
		t.Fatalf("sample=3 时只应返回 3 个地址，实得 %d: %v", len(limited), limited)
	}
	// 地址不能重复。
	seen := map[string]struct{}{}
	for _, ip := range all {
		if _, dup := seen[ip.String()]; dup {
			t.Fatalf("抽样出现重复地址: %s", ip)
		}
		seen[ip.String()] = struct{}{}
	}
	// sample 上限：超过 60 按 60 处理。
	if got := normalizeDiscoverSample(500); got != discoverSampleMax {
		t.Fatalf("sample 上限应为 %d，实得 %d", discoverSampleMax, got)
	}
	if got := normalizeDiscoverSample(0); got != discoverSampleDefault {
		t.Fatalf("sample 缺省应为 %d，实得 %d", discoverSampleDefault, got)
	}
}

func TestDiscoverReturnsOnlyVerifiedSortedByLatency(t *testing.T) {
	srv := newFakeRanges(t, testRangesJSON, http.StatusOK)
	// 两个前缀各抽 2 个地址共 4 个：只放行 .128（慢）与 .255（快），其余失败。
	slow := "203.0.113.128"
	fast := "198.51.100.255"
	probe := func(ctx context.Context, _ string, ip net.IP) error {
		switch ip.String() {
		case slow:
			select {
			case <-time.After(25 * time.Millisecond):
			case <-ctx.Done():
				return ctx.Err()
			}
			return nil
		case fast:
			return nil
		default:
			return errors.New("测试环境拒绝自证")
		}
	}
	pool := newDiscoverPool(t, srv.URL, probe)

	results, err := pool.Discover(context.Background(), 8)
	if err != nil {
		t.Fatalf("Discover 失败: %v", err)
	}
	if len(results) != 2 {
		t.Fatalf("只应返回通过自证的 2 个地址，实得 %d: %v", len(results), results)
	}
	if results[0].IP != fast || results[1].IP != slow {
		t.Fatalf("应按延迟升序，实得: %v", results)
	}
	if results[0].Latency > results[1].Latency {
		t.Fatalf("延迟数据异常（快的反而更慢）: %v", results)
	}
}

func TestDiscoverReportsRangesFailure(t *testing.T) {
	srv := newFakeRanges(t, "boom", http.StatusInternalServerError)
	pool := newDiscoverPool(t, srv.URL, func(context.Context, string, net.IP) error { return nil })

	if _, err := pool.Discover(context.Background(), 8); err == nil {
		t.Fatalf("网段拉取失败必须返回错误，不能静默当成空结果")
	}
}

func TestPoolAppliedPriorityOrder(t *testing.T) {
	withStatic(t, "api.themoviedb.org", net.IPv4(198, 51, 100, 9), net.IPv4(198, 51, 100, 10))
	t.Setenv("MEBOX_TMDB_IPS", "198.51.100.77")

	// DoH 不可用，候选只剩 env + 落库名单 + 静态表，顺序可预期。
	srv := httptest.NewServer(http.HandlerFunc(func(http.ResponseWriter, *http.Request) {}))
	endpoint := srv.URL
	srv.Close()
	pool := NewIPPool(newTestResolver(t, endpoint))

	pool.SetApplied([]string{"198.51.100.88", " 198.51.100.89 ", "not-an-ip", "2606:4700::1"})
	candidates := pool.Candidates(context.Background(), "api.themoviedb.org")

	want := []string{"198.51.100.77", "198.51.100.88", "198.51.100.89", "198.51.100.9", "198.51.100.10"}
	if len(candidates) != len(want) {
		t.Fatalf("候选数量不符，期望 %v，实得 %v", want, candidates)
	}
	for i, ip := range candidates {
		if ip.String() != want[i] {
			t.Fatalf("候选优先级应为 env > applied > static，第 %d 位期望 %s 实得 %s（全量 %v）",
				i, want[i], ip.String(), candidates)
		}
	}
	// SetApplied 应过滤非法项并去重。
	if applied := pool.Applied(); len(applied) != 2 {
		t.Fatalf("落库名单应只留 2 个合法 IPv4，实得 %v", applied)
	}
}
