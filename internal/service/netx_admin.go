package service

// TMDb 的 IP 钉选名单有三层来源：环境变量（运维手工钉死，最高）、数据库落库
// 名单（自动发现或管理接口手动选取）、内置静态表。本文件管理中间那层：
//
//   - Status：看当前生效的名单、来源、上次扫描结果；
//   - Refresh：拉 CloudFront 网段 → 抽样自证 → 可选写入（source=auto）；
//   - Apply：管理员手动贴 IP，逐个自证，通过的才落库（source=manual）；
//   - Clear：删掉两个 key，回到静态表 + DoH；
//   - Start：启动时补一次过期扫描，之后每 24h 一次（MEBOX_TMDB_AUTOIPS=0 可关）。
//
// 落库内容走现有 settings 仓储，不新建表：
//
//	netx.tmdb_ips         {"ips":["..."],"updated_at":"RFC3339"}
//	netx.tmdb_ips_source  auto / manual
//
// 写库后必须调用 netx.DefaultPool().SetApplied，否则拨号器还在用旧名单。

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"net"
	"os"
	"strings"
	"sync"
	"time"

	"go.uber.org/zap"

	"github.com/truewhile/MeBox/internal/config"
	"github.com/truewhile/MeBox/internal/helper"
	"github.com/truewhile/MeBox/internal/netx"
	"github.com/truewhile/MeBox/internal/repository"
)

const (
	// SettingNetxTMDbIPs 保存落库的候选名单（JSON）。
	SettingNetxTMDbIPs = "netx.tmdb_ips"
	// SettingNetxTMDbIPsSource 保存名单来源：auto（自动发现）/ manual（手动选取）。
	SettingNetxTMDbIPsSource = "netx.tmdb_ips_source"

	// netxIPsSourceAuto 表示名单由 Discover 自动写入。
	netxIPsSourceAuto = "auto"
	// netxIPsSourceManual 表示名单由管理员手动选取。
	netxIPsSourceManual = "manual"

	// netxAutoInterval 是定期自维护的间隔。
	netxAutoInterval = 24 * time.Hour
	// netxStaleAfter 是「名单算过期」的时长：超过就补一次扫描。
	netxStaleAfter = 7 * 24 * time.Hour
	// netxDiscoverSample 是自动维护默认抽样数。
	netxDiscoverSample = 20
	// netxVerifyConcurrency 限制手动选取时同时自证的 IP 数。
	netxVerifyConcurrency = 8
)

// netxSettingsStore 是 service 需要的最小仓储面：生效仓储为 *repository.SettingRepository。
// 抽成接口是为了单测能注入内存假实现，不用起数据库。
type netxSettingsStore interface {
	Get(ctx context.Context, key string) (string, error)
	Set(ctx context.Context, key, value string) error
	Delete(ctx context.Context, key string) error
}

// netxIPsRecord 是 netx.tmdb_ips 的落库结构。
type netxIPsRecord struct {
	IPs       []string `json:"ips"`
	UpdatedAt string   `json:"updated_at"`
}

// NetxStatus 是管理接口的状态视图。
type NetxStatus struct {
	Enabled           bool              `json:"enabled"`
	Source            string            `json:"source"`
	Applied           []string          `json:"applied"`
	UpdatedAt         string            `json:"updated_at"`
	StaticCount       int               `json:"static_count"`
	LastProbe         []netx.VerifiedIP `json:"last_probe"`
	AutoIntervalHours int               `json:"auto_interval_hours"`
}

// NetxApplyResult 是手动选取的校验结果：通过才收，其余原样回给管理员。
type NetxApplyResult struct {
	Accepted []string `json:"accepted"`
	Rejected []string `json:"rejected"`
}

// NetxAdminService 维护 TMDb 的落库 IP 名单。
type NetxAdminService struct {
	cfg      *config.Config
	log      *zap.Logger
	settings netxSettingsStore
	pool     *netx.IPPool
	// host 是自证用的域名：CloudFront 按 SNI 路由，用主域名验证即可。
	host string
	now  func() time.Time

	mu        sync.Mutex
	lastProbe []netx.VerifiedIP
}

// NewNetxAdminService 构造服务。cfg/log/repos 与其他 service 一致注入；
// 拨号器与服务层共用 netx.DefaultPool()，这样写入的名单下一个请求就生效。
func NewNetxAdminService(cfg *config.Config, log *zap.Logger, repos *repository.Container) *NetxAdminService {
	svc := &NetxAdminService{
		cfg:  cfg,
		log:  log,
		pool: netx.DefaultPool(),
		host: netx.TMDbHosts[0],
		now:  time.Now,
	}
	if repos != nil {
		svc.settings = repos.Setting
	}
	return svc
}

// Status 返回当前生效的名单与上次扫描结果。读库失败按未配置处理，不报错。
func (s *NetxAdminService) Status(ctx context.Context) (NetxStatus, error) {
	record, source := s.loadRecord(ctx)

	s.mu.Lock()
	probe := append([]netx.VerifiedIP(nil), s.lastProbe...)
	s.mu.Unlock()

	applied := record.IPs
	if applied == nil {
		applied = []string{}
	}
	return NetxStatus{
		Enabled:           shouldPinTMDb(s.cfg),
		Source:            source,
		Applied:           applied,
		UpdatedAt:         record.UpdatedAt,
		StaticCount:       netx.StaticCandidateCount(),
		LastProbe:         probe,
		AutoIntervalHours: int(netxAutoInterval / time.Hour),
	}, nil
}

// Refresh 拉网段 → 抽样自证，返回通过者（按延迟升序）。
//
// apply=true 且至少有一个通过者时写入 settings（source=auto）并立即生效；
// 一个都没通过时保留旧名单，避免一次网络抖动把可用名单清空。
func (s *NetxAdminService) Refresh(ctx context.Context, sample int, apply bool) ([]netx.VerifiedIP, error) {
	if s.pool == nil {
		return nil, errors.New("netx: 候选池未初始化")
	}
	results, err := s.pool.Discover(ctx, sample)
	if err != nil {
		return nil, fmt.Errorf("netx: 发现候选 IP 失败: %w", err)
	}

	s.mu.Lock()
	s.lastProbe = results
	s.mu.Unlock()

	if !apply {
		return results, nil
	}
	if len(results) == 0 {
		if s.log != nil {
			s.log.Warn("netx: 本轮没扫到可用 TMDb IP，保留现有名单")
		}
		return results, nil
	}
	ips := make([]string, 0, len(results))
	for _, item := range results {
		ips = append(ips, item.IP)
	}
	if err := s.persist(ctx, ips, netxIPsSourceAuto); err != nil {
		return results, err
	}
	if s.log != nil {
		s.log.Info("netx: 已自动更新 TMDb IP 名单",
			zap.Int("accepted", len(ips)), zap.Strings("ips", ips))
	}
	return results, nil
}

// Apply 手动选取：逐个自证，通过才落库（source=manual），返回接受与拒绝的清单。
//
// 全部都不通过时不写库——管理员一次误操作不该把正在用的名单清掉。
func (s *NetxAdminService) Apply(ctx context.Context, ips []string) (NetxApplyResult, error) {
	result := NetxApplyResult{Accepted: []string{}, Rejected: []string{}}
	if s.pool == nil {
		return result, errors.New("netx: 候选池未初始化")
	}
	accepted, rejected := s.verifyAll(ctx, ips)
	result.Accepted = accepted
	result.Rejected = rejected
	if len(accepted) == 0 {
		return result, nil
	}
	if err := s.persist(ctx, accepted, netxIPsSourceManual); err != nil {
		return result, err
	}
	if s.log != nil {
		s.log.Info("netx: 已保存手动选取的 TMDb IP",
			zap.Strings("accepted", accepted), zap.Strings("rejected", rejected))
	}
	return result, nil
}

// Clear 删除两个 key，名单回到内置静态表 + DoH。
func (s *NetxAdminService) Clear(ctx context.Context) error {
	if s.settings == nil {
		return errors.New("netx: settings 仓储不可用")
	}
	if err := s.settings.Delete(ctx, SettingNetxTMDbIPs); err != nil {
		return fmt.Errorf("netx: 清除 TMDb IP 名单失败: %w", err)
	}
	if err := s.settings.Delete(ctx, SettingNetxTMDbIPsSource); err != nil {
		return fmt.Errorf("netx: 清除 TMDb IP 名单来源失败: %w", err)
	}
	if s.pool != nil {
		s.pool.SetApplied(nil)
	}
	if s.log != nil {
		s.log.Info("netx: 已清除落库的 TMDb IP 名单，回到静态表 + DoH")
	}
	return nil
}

// Start 载入已存名单并启动自动维护循环。
//
// 启动时：先把库里的名单灌进共享池（否则重启后拨号器要等第一次扫描才用上），
// 再判断是否该补扫；之后每 24h 一次。MEBOX_TMDB_AUTOIPS=0 只关自动扫描，
// 已存名单照常载入。
func (s *NetxAdminService) Start(ctx context.Context) {
	s.loadAppliedToPool(ctx)
	if netxAutoDisabled() {
		if s.log != nil {
			s.log.Info("netx: MEBOX_TMDB_AUTOIPS 已关闭 TMDb IP 自动维护")
		}
		return
	}
	helper.Go(s.log, "service.netxAutoIPs", func() { s.autoLoop(ctx) })
}

// autoLoop 启动时补一次（若过期），之后按 24h 周期执行。
func (s *NetxAdminService) autoLoop(ctx context.Context) {
	if _, err := s.autoRefresh(ctx); err != nil && s.log != nil {
		s.log.Warn("netx: 启动时自动发现 TMDb IP 失败", zap.Error(err))
	}
	ticker := time.NewTicker(netxAutoInterval)
	defer ticker.Stop()
	for {
		select {
		case <-ctx.Done():
			return
		case <-ticker.C:
			if _, err := s.autoRefresh(ctx); err != nil && s.log != nil {
				s.log.Warn("netx: 定期自动发现 TMDb IP 失败", zap.Error(err))
			}
		}
	}
}

// autoRefresh 在名单过期时跑一次 Refresh(apply=true)，返回本轮是否真的扫了。
//
// 判定条件：
//   - 来源是 manual 且名单非空 → 跳过，不覆盖管理员的选择；
//   - updated_at 为空或早于 7 天 → 触发扫描；
//   - 其余情况视为新鲜，跳过。
func (s *NetxAdminService) autoRefresh(ctx context.Context) (bool, error) {
	record, source := s.loadRecord(ctx)
	if source == netxIPsSourceManual && len(record.IPs) > 0 {
		if s.log != nil {
			s.log.Debug("netx: 名单为手动选取，跳过自动发现")
		}
		return false, nil
	}
	updated := parseNetxTime(record.UpdatedAt)
	if !updated.IsZero() && s.now().Sub(updated) < netxStaleAfter {
		return false, nil
	}
	if _, err := s.Refresh(ctx, netxDiscoverSample, true); err != nil {
		return false, fmt.Errorf("netx: 自动发现 TMDb IP 失败: %w", err)
	}
	return true, nil
}

// verifyAll 自证每个候选并保持输入顺序，返回 (通过, 拒绝)。
//
// 并发 8 路：管理接口一次可能贴十几个 IP，串行 3s 超时会把 HTTP 请求拖到分钟级；
// 并发度与池内自证保持一致，避免一瞬间打出上百个连接。
func (s *NetxAdminService) verifyAll(ctx context.Context, ips []string) ([]string, []string) {
	type probeItem struct {
		key  string
		ip   net.IP
		pass bool
	}

	items := make([]probeItem, 0, len(ips))
	rejected := make([]string, 0, len(ips))
	seen := make(map[string]struct{}, len(ips))
	for _, raw := range ips {
		value := strings.TrimSpace(raw)
		parsed := net.ParseIP(value)
		if parsed == nil || parsed.To4() == nil {
			rejected = append(rejected, value)
			continue
		}
		key := parsed.To4().String()
		if _, dup := seen[key]; dup {
			continue
		}
		seen[key] = struct{}{}
		items = append(items, probeItem{key: key, ip: parsed})
	}

	var wg sync.WaitGroup
	sem := make(chan struct{}, netxVerifyConcurrency)
	for i := range items {
		item := &items[i]
		wg.Add(1)
		go func() {
			defer wg.Done()
			sem <- struct{}{}
			defer func() { <-sem }()
			item.pass = s.pool.Probe(ctx, s.host, item.ip) == nil
		}()
	}
	wg.Wait()

	accepted := make([]string, 0, len(items))
	for _, item := range items {
		if item.pass {
			accepted = append(accepted, item.key)
			continue
		}
		rejected = append(rejected, item.key)
	}
	return accepted, rejected
}

// persist 写入 JSON 名单 + 来源，并立刻应用到共享池。
func (s *NetxAdminService) persist(ctx context.Context, ips []string, source string) error {
	if s.settings == nil {
		return errors.New("netx: settings 仓储不可用")
	}
	record := netxIPsRecord{
		IPs:       ips,
		UpdatedAt: s.now().UTC().Format(time.RFC3339),
	}
	raw, err := json.Marshal(record)
	if err != nil {
		return fmt.Errorf("netx: 序列化 TMDb IP 名单失败: %w", err)
	}
	if err := s.settings.Set(ctx, SettingNetxTMDbIPs, string(raw)); err != nil {
		return fmt.Errorf("netx: 写入 TMDb IP 名单失败: %w", err)
	}
	if err := s.settings.Set(ctx, SettingNetxTMDbIPsSource, source); err != nil {
		return fmt.Errorf("netx: 写入 TMDb IP 名单来源失败: %w", err)
	}
	if s.pool != nil {
		s.pool.SetApplied(ips)
	}
	return nil
}

// loadAppliedToPool 把库里的名单灌进共享池（重启后立即生效）。
func (s *NetxAdminService) loadAppliedToPool(ctx context.Context) {
	record, _ := s.loadRecord(ctx)
	if len(record.IPs) == 0 || s.pool == nil {
		return
	}
	s.pool.SetApplied(record.IPs)
	if s.log != nil {
		s.log.Info("netx: 已载入落库的 TMDb IP 名单",
			zap.Int("count", len(record.IPs)), zap.Strings("ips", record.IPs))
	}
}

// loadRecord 读名单与来源；读失败 / 空值一律视为未配置（返回零值 + 空来源）。
func (s *NetxAdminService) loadRecord(ctx context.Context) (netxIPsRecord, string) {
	var record netxIPsRecord
	if s.settings == nil {
		return record, ""
	}
	raw, err := s.settings.Get(ctx, SettingNetxTMDbIPs)
	if err != nil {
		if s.log != nil {
			s.log.Warn("netx: 读取 TMDb IP 名单失败，按未配置处理", zap.Error(err))
		}
		return record, ""
	}
	raw = strings.TrimSpace(raw)
	if raw == "" {
		return record, ""
	}
	if err := json.Unmarshal([]byte(raw), &record); err != nil {
		if s.log != nil {
			s.log.Warn("netx: TMDb IP 名单不是合法 JSON，按未配置处理", zap.Error(err))
		}
		return netxIPsRecord{}, ""
	}
	record.IPs = dedupeIPList(record.IPs)

	source, err := s.settings.Get(ctx, SettingNetxTMDbIPsSource)
	if err != nil {
		source = ""
	}
	return record, strings.TrimSpace(source)
}

// parseNetxTime 解析 RFC3339 时间；非法值返回零值（视为「从来没有」）。
func parseNetxTime(value string) time.Time {
	value = strings.TrimSpace(value)
	if value == "" {
		return time.Time{}
	}
	parsed, err := time.Parse(time.RFC3339, value)
	if err != nil {
		return time.Time{}
	}
	return parsed
}

// netxAutoDisabled 判断是否用 MEBOX_TMDB_AUTOIPS 关闭自动维护。
func netxAutoDisabled() bool {
	switch strings.ToLower(strings.TrimSpace(os.Getenv("MEBOX_TMDB_AUTOIPS"))) {
	case "0", "false", "off", "no":
		return true
	default:
		return false
	}
}

// dedupeIPList 去重并保持首次出现的顺序，顺带丢掉空串。
func dedupeIPList(values []string) []string {
	seen := make(map[string]struct{}, len(values))
	out := make([]string, 0, len(values))
	for _, value := range values {
		value = strings.TrimSpace(value)
		if value == "" {
			continue
		}
		if _, dup := seen[value]; dup {
			continue
		}
		seen[value] = struct{}{}
		out = append(out, value)
	}
	return out
}
