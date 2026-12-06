package netx

// 拨号器测试：核心是「只换拨号目标，不碰 URL / TLS SNI」。
// 断言只看 DialContext 收到的 address，不构造真实 http.Transport。

import (
	"context"
	"errors"
	"net"
	"sync"
	"testing"
	"time"
)

// seedVerified 直接往池子里塞自证通过的 IP，绕开真实 probe。
func seedVerified(pool *IPPool, host string, ips ...net.IP) {
	now := time.Now()
	entries := make([]verifiedIP, 0, len(ips))
	for i, ip := range ips {
		entries = append(entries, verifiedIP{
			ip:          ip,
			lastSuccess: now,
			until:       now.Add(time.Hour),
			order:       i,
		})
	}
	pool.verified[host] = entries
}

// recordingDialer 记录每次拨号地址，可按 IP 伪造失败。
type recordingDialer struct {
	mu       sync.Mutex
	addrs    []string
	failAddr map[string]bool
}

func (r *recordingDialer) dial(_ context.Context, _, address string) (net.Conn, error) {
	r.mu.Lock()
	r.addrs = append(r.addrs, address)
	r.mu.Unlock()
	if r.failAddr[address] {
		return nil, errors.New("伪造的拨号失败")
	}
	client, server := net.Pipe()
	_ = server.Close()
	return client, nil
}

func (r *recordingDialer) recorded() []string {
	r.mu.Lock()
	defer r.mu.Unlock()
	out := make([]string, len(r.addrs))
	copy(out, r.addrs)
	return out
}

func newTestDialer(t *testing.T) (*PinnedDialer, *recordingDialer) {
	t.Helper()
	d := NewPinnedDialer("api.themoviedb.org")
	d.perIPTimeout = 200 * time.Millisecond
	// 任何候选都自证失败：测试只关心拨号层，不碰真实网络。
	d.pool.probe = func(context.Context, string, net.IP) error {
		return errors.New("测试环境拒绝自证")
	}
	rec := &recordingDialer{failAddr: map[string]bool{}}
	d.dialFn = rec.dial
	return d, rec
}

func TestPinnedDialerDialsVerifiedIP(t *testing.T) {
	d, rec := newTestDialer(t)
	seedVerified(d.pool, "api.themoviedb.org", net.IPv4(198, 51, 100, 7))

	var gotHost, gotIP string
	d.OnConnect = func(host string, ip net.IP) { gotHost, gotIP = host, ip.String() }

	conn, err := d.DialContext(context.Background(), "tcp", "api.themoviedb.org:443")
	if err != nil {
		t.Fatalf("拨号失败: %v", err)
	}
	_ = conn.Close()

	// 拨号目标是解析出的 IP，调用方传入的仍是原域名：TLS SNI 由标准库按域名生成。
	if addrs := rec.recorded(); len(addrs) != 1 || addrs[0] != "198.51.100.7:443" {
		t.Fatalf("拨号地址不符: %v", addrs)
	}
	if gotHost != "api.themoviedb.org" || gotIP != "198.51.100.7" {
		t.Fatalf("OnConnect 回调不符: host=%q ip=%q", gotHost, gotIP)
	}
}

func TestPinnedDialerPassesThroughUnlistedHost(t *testing.T) {
	d, rec := newTestDialer(t)
	seedVerified(d.pool, "api.themoviedb.org", net.IPv4(198, 51, 100, 7))

	conn, err := d.DialContext(context.Background(), "tcp", "example.com:443")
	if err != nil {
		t.Fatalf("名单外地址应原样透传: %v", err)
	}
	_ = conn.Close()

	if addrs := rec.recorded(); len(addrs) != 1 || addrs[0] != "example.com:443" {
		t.Fatalf("名单外地址不应改写，实得: %v", addrs)
	}
}

func TestPinnedDialerRotatesOnFirstIPFailure(t *testing.T) {
	d, rec := newTestDialer(t)
	seedVerified(d.pool, "api.themoviedb.org", net.IPv4(198, 51, 100, 7), net.IPv4(198, 51, 100, 8))
	rec.failAddr["198.51.100.7:443"] = true

	conn, err := d.DialContext(context.Background(), "tcp", "api.themoviedb.org:443")
	if err != nil {
		t.Fatalf("第一个 IP 失败后应换下一个: %v", err)
	}
	_ = conn.Close()

	want := []string{"198.51.100.7:443", "198.51.100.8:443"}
	if got := rec.recorded(); len(got) != 2 || got[0] != want[0] || got[1] != want[1] {
		t.Fatalf("拨号顺序不符: %v", got)
	}

	// 失败的 IP 进入冷却，下一次直接从好的 IP 开始。
	rec.failAddr = map[string]bool{}
	if _, err := d.DialContext(context.Background(), "tcp", "api.themoviedb.org:443"); err != nil {
		t.Fatalf("第二次拨号失败: %v", err)
	}
	addrs := rec.recorded()
	if last := addrs[len(addrs)-1]; last != "198.51.100.8:443" {
		t.Fatalf("冷却未生效，最后一次拨号: %s", last)
	}
}

func TestPinnedDialerFallsBackToSystemDial(t *testing.T) {
	d, rec := newTestDialer(t)
	// 池子为空：模拟所有候选都没通过自证。
	seedVerified(d.pool, "api.themoviedb.org")

	conn, err := d.DialContext(context.Background(), "tcp", "api.themoviedb.org:443")
	if err != nil {
		t.Fatalf("没有可用 IP 时应退回系统默认拨号: %v", err)
	}
	_ = conn.Close()

	if addrs := rec.recorded(); len(addrs) != 1 || addrs[0] != "api.themoviedb.org:443" {
		t.Fatalf("兜底拨号地址不符: %v", addrs)
	}
}

func TestPinnedDialerReturnsErrorWhenEverythingFails(t *testing.T) {
	d, rec := newTestDialer(t)
	seedVerified(d.pool, "api.themoviedb.org", net.IPv4(198, 51, 100, 7))
	rec.failAddr["198.51.100.7:443"] = true
	rec.failAddr["api.themoviedb.org:443"] = true

	if _, err := d.DialContext(context.Background(), "tcp", "api.themoviedb.org:443"); err == nil {
		t.Fatalf("全部失败时应返回错误")
	}
	if addrs := rec.recorded(); len(addrs) != 2 {
		t.Fatalf("应先试钉选 IP 再试系统兜底，实得: %v", addrs)
	}
}
