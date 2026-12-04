package service

// TMDb 落库 IP 名单的单测：Apply 的「自证通过才收」、Refresh 只看不写、
// 自动维护的「新鲜就跳过 / 过期就补扫」。网段与自证全部用假实现，
// 设置仓储换成内存版，不碰数据库与外网。

import (
	"context"
	"encoding/json"
	"errors"
	"net"
	"net/http"
	"net/http/httptest"
	"sync"
	"testing"
	"time"

	"go.uber.org/zap"

	"github.com/truewhile/MeBox/internal/config"
	"github.com/truewhile/MeBox/internal/netx"
)

// fakeNetxSettings 是 netxSettingsStore 的内存实现。
type fakeNetxSettings struct {
	mu   sync.Mutex
	data map[string]string
}

func newFakeNetxSettings() *fakeNetxSettings {
	return &fakeNetxSettings{data: map[string]string{}}
}

func (f *fakeNetxSettings) Get(_ context.Context, key string) (string, error) {
	f.mu.Lock()
	defer f.mu.Unlock()
	return f.data[key], nil
}

func (f *fakeNetxSettings) Set(_ context.Context, key, value string) error {
	f.mu.Lock()
	defer f.mu.Unlock()
	f.data[key] = value
	return nil
}

func (f *fakeNetxSettings) Delete(_ context.Context, key string) error {
	f.mu.Lock()
	defer f.mu.Unlock()
	delete(f.data, key)
	return nil
}

func (f *fakeNetxSettings) raw(key string) string {
	f.mu.Lock()
	defer f.mu.Unlock()
	return f.data[key]
}

// fakeRangesServer 起一个假网段服务：两个 CLOUDFRONT 前缀，各抽 2 个地址。
func fakeRangesServer(t *testing.T) *httptest.Server {
	t.Helper()
	body := `{"prefixes":[
		{"ip_prefix":"203.0.113.0/24","service":"CLOUDFRONT"},
		{"ip_prefix":"198.51.100.0/24","service":"CLOUDFRONT"},
		{"ip_prefix":"10.0.0.0/24","service":"AMAZON"}
	]}`
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
		_, _ = w.Write([]byte(body))
	}))
	t.Cleanup(srv.Close)
	return srv
}

// newNetxTestService 构造一个用内存设置 + 假网段 + 假探针的服务实例。
func newNetxTestService(t *testing.T, rangesURL string, probe func(ctx context.Context, host string, ip net.IP) error) (*NetxAdminService, *netx.IPPool, *fakeNetxSettings) {
	t.Helper()
	pool := netx.NewIPPool(nil)
	pool.SetHooks(netx.Hooks{RangesURL: rangesURL, Probe: probe})
	settings := newFakeNetxSettings()

	svc := NewNetxAdminService(&config.Config{}, zap.NewNop(), nil)
	svc.settings = settings
	svc.pool = pool
	svc.now = func() time.Time { return time.Date(2026, 12, 4, 12, 0, 0, 0, time.UTC) }
	return svc, pool, settings
}

// allowOnly 只放行名单内的 IP。
func allowOnly(allowed ...string) func(context.Context, string, net.IP) error {
	set := make(map[string]struct{}, len(allowed))
	for _, ip := range allowed {
		set[ip] = struct{}{}
	}
	return func(_ context.Context, _ string, ip net.IP) error {
		if _, ok := set[ip.String()]; ok {
			return nil
		}
		return errors.New("测试环境拒绝自证")
	}
}

// decodeStored 解析落库的 netx.tmdb_ips。
func decodeStored(t *testing.T, settings *fakeNetxSettings) netxIPsRecord {
	t.Helper()
	raw := settings.raw(SettingNetxTMDbIPs)
	if raw == "" {
		t.Fatalf("没有写入 %s", SettingNetxTMDbIPs)
	}
	var record netxIPsRecord
	if err := json.Unmarshal([]byte(raw), &record); err != nil {
		t.Fatalf("落库 JSON 解析失败: %v (原文 %s)", err, raw)
	}
	return record
}

func TestNetxApplyRejectsUnverifiedIPs(t *testing.T) {
	svc, pool, settings := newNetxTestService(t, "", allowOnly("203.0.113.5"))

	result, err := svc.Apply(context.Background(), []string{"203.0.113.5", "203.0.113.6", "not-an-ip"})
	if err != nil {
		t.Fatalf("Apply 失败: %v", err)
	}
	if len(result.Accepted) != 1 || result.Accepted[0] != "203.0.113.5" {
		t.Fatalf("只应收下自证通过的 IP，实得 %v", result.Accepted)
	}
	if len(result.Rejected) != 2 {
		t.Fatalf("两个坏输入都应被拒绝，实得 %v", result.Rejected)
	}

	record := decodeStored(t, settings)
	if len(record.IPs) != 1 || record.IPs[0] != "203.0.113.5" {
		t.Fatalf("落库名单不符: %v", record.IPs)
	}
	if source := settings.raw(SettingNetxTMDbIPsSource); source != netxIPsSourceManual {
		t.Fatalf("来源应为 %s，实得 %q", netxIPsSourceManual, source)
	}
	if _, err := time.Parse(time.RFC3339, record.UpdatedAt); err != nil {
		t.Fatalf("updated_at 必须是 RFC3339，实得 %q: %v", record.UpdatedAt, err)
	}
	if applied := pool.Applied(); len(applied) != 1 || applied[0] != "203.0.113.5" {
		t.Fatalf("写入后应立即作用到共享池，实得 %v", applied)
	}
}

func TestNetxApplyKeepsListWhenNothingAccepted(t *testing.T) {
	svc, _, settings := newNetxTestService(t, "", allowOnly())

	result, err := svc.Apply(context.Background(), []string{"203.0.113.5"})
	if err != nil {
		t.Fatalf("Apply 失败: %v", err)
	}
	if len(result.Accepted) != 0 || len(result.Rejected) != 1 {
		t.Fatalf("全部不自证时应全部拒绝，实得 %+v", result)
	}
	if raw := settings.raw(SettingNetxTMDbIPs); raw != "" {
		t.Fatalf("全部拒绝时不应写库，实得 %s", raw)
	}
}

func TestNetxRefreshDryRunDoesNotPersist(t *testing.T) {
	srv := fakeRangesServer(t)
	svc, _, settings := newNetxTestService(t, srv.URL, allowOnly("203.0.113.128"))

	results, err := svc.Refresh(context.Background(), 8, false)
	if err != nil {
		t.Fatalf("Refresh 失败: %v", err)
	}
	if len(results) != 1 || results[0].IP != "203.0.113.128" {
		t.Fatalf("应只返回自证通过的地址，实得 %v", results)
	}
	if raw := settings.raw(SettingNetxTMDbIPs); raw != "" {
		t.Fatalf("apply=false 不应写库，实得 %s", raw)
	}
	if source := settings.raw(SettingNetxTMDbIPsSource); source != "" {
		t.Fatalf("apply=false 不应写来源，实得 %q", source)
	}
}

func TestNetxRefreshApplyPersistsAndApplies(t *testing.T) {
	srv := fakeRangesServer(t)
	svc, pool, settings := newNetxTestService(t, srv.URL, allowOnly("203.0.113.128", "198.51.100.128"))

	results, err := svc.Refresh(context.Background(), 8, true)
	if err != nil {
		t.Fatalf("Refresh 失败: %v", err)
	}
	if len(results) != 2 {
		t.Fatalf("应留下 2 个通过自证的地址，实得 %v", results)
	}
	record := decodeStored(t, settings)
	if len(record.IPs) != 2 {
		t.Fatalf("落库名单应为 2 个，实得 %v", record.IPs)
	}
	if source := settings.raw(SettingNetxTMDbIPsSource); source != netxIPsSourceAuto {
		t.Fatalf("来源应为 %s，实得 %q", netxIPsSourceAuto, source)
	}
	if applied := pool.Applied(); len(applied) != 2 {
		t.Fatalf("落库后应立即作用到共享池，实得 %v", applied)
	}

	// Status 应能读到刚写入的名单。
	status, err := svc.Status(context.Background())
	if err != nil {
		t.Fatalf("Status 失败: %v", err)
	}
	if status.Source != netxIPsSourceAuto || len(status.Applied) != 2 {
		t.Fatalf("Status 名单不符: %+v", status)
	}
	if len(status.LastProbe) != 2 {
		t.Fatalf("Status 应带上上次扫描结果，实得 %v", status.LastProbe)
	}
}

func TestNetxAutoRefreshSkipsFresh(t *testing.T) {
	svc, _, settings := newNetxTestService(t, "http://127.0.0.1:1/nope", func(context.Context, string, net.IP) error {
		t.Fatalf("名单新鲜时不应触发扫描")
		return nil
	})
	// 1 小时前更新：视为新鲜。
	fresh := time.Date(2026, 12, 4, 11, 0, 0, 0, time.UTC).Format(time.RFC3339)
	_ = settings.Set(context.Background(), SettingNetxTMDbIPs,
		`{"ips":["203.0.113.5"],"updated_at":"`+fresh+`"}`)
	_ = settings.Set(context.Background(), SettingNetxTMDbIPsSource, netxIPsSourceAuto)

	triggered, err := svc.autoRefresh(context.Background())
	if err != nil {
		t.Fatalf("autoRefresh 失败: %v", err)
	}
	if triggered {
		t.Fatalf("updated_at 新鲜时不应触发扫描")
	}

	// 手动选取的名单即使过期也不该被自动覆盖。
	stale := time.Date(2026, 11, 1, 0, 0, 0, 0, time.UTC).Format(time.RFC3339)
	_ = settings.Set(context.Background(), SettingNetxTMDbIPs,
		`{"ips":["203.0.113.5"],"updated_at":"`+stale+`"}`)
	_ = settings.Set(context.Background(), SettingNetxTMDbIPsSource, netxIPsSourceManual)

	triggered, err = svc.autoRefresh(context.Background())
	if err != nil {
		t.Fatalf("autoRefresh 失败: %v", err)
	}
	if triggered {
		t.Fatalf("source=manual 时不应自动覆盖")
	}
}

func TestNetxAutoRefreshTriggersWhenStale(t *testing.T) {
	srv := fakeRangesServer(t)
	svc, _, settings := newNetxTestService(t, srv.URL, allowOnly("203.0.113.128"))

	// 8 天前更新：已过期，应触发补扫。
	stale := time.Date(2026, 11, 26, 0, 0, 0, 0, time.UTC).Format(time.RFC3339)
	_ = settings.Set(context.Background(), SettingNetxTMDbIPs,
		`{"ips":["203.0.113.99"],"updated_at":"`+stale+`"}`)
	_ = settings.Set(context.Background(), SettingNetxTMDbIPsSource, netxIPsSourceAuto)

	triggered, err := svc.autoRefresh(context.Background())
	if err != nil {
		t.Fatalf("autoRefresh 失败: %v", err)
	}
	if !triggered {
		t.Fatalf("名单过期时应触发扫描")
	}
	record := decodeStored(t, settings)
	if len(record.IPs) != 1 || record.IPs[0] != "203.0.113.128" {
		t.Fatalf("过期补扫应替换名单，实得 %v", record.IPs)
	}
	if record.UpdatedAt != svc.now().UTC().Format(time.RFC3339) {
		t.Fatalf("updated_at 应刷新为当前时间，实得 %q", record.UpdatedAt)
	}

	// updated_at 为空同样算过期。
	_ = settings.Set(context.Background(), SettingNetxTMDbIPs, `{"ips":[]}`)
	triggered, err = svc.autoRefresh(context.Background())
	if err != nil {
		t.Fatalf("autoRefresh 失败: %v", err)
	}
	if !triggered {
		t.Fatalf("updated_at 为空时应触发扫描")
	}
}

func TestNetxClearDropsStoredList(t *testing.T) {
	svc, pool, settings := newNetxTestService(t, "", allowOnly("203.0.113.5"))
	if _, err := svc.Apply(context.Background(), []string{"203.0.113.5"}); err != nil {
		t.Fatalf("Apply 失败: %v", err)
	}

	if err := svc.Clear(context.Background()); err != nil {
		t.Fatalf("Clear 失败: %v", err)
	}
	if settings.raw(SettingNetxTMDbIPs) != "" || settings.raw(SettingNetxTMDbIPsSource) != "" {
		t.Fatalf("Clear 应删掉两个 key")
	}
	if applied := pool.Applied(); len(applied) != 0 {
		t.Fatalf("Clear 后共享池应清空，实得 %v", applied)
	}
}
