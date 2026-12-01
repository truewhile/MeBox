// EmbyRemoteService 是「远程 Emby 联邦聚合」核心：把挂载的远程 Emby 服务器
// 作为外部媒体源，通过 MeBox 的 Emby 兼容 API 透出。
//
// 设计要点：
//   - 远程媒体的元数据完全不落库：每次请求实时向远程 Emby 拉取；
//   - 条目 ID 用 embyremote~{accountID}~{remoteID} 伪装（见 emby_remote_ids.go），
//     客户端拿伪装 ID 回来时按账号路由回远程；
//   - 播放分流由账号级 proxy_play 配置决定：
//     不代理（默认）= MediaSource 下发热门远程绝对 URL，播放字节完全不经过 MeBox；
//     代理 = 下发 MeBox 本地 /Videos/{encoded} 端点，由 ProxyVideoStream 反向拉流。
//
// 配置复用 STRM 账号体系（StrmAccount.Provider = emby_remote），CRUD/加密/连通
// 测试全部走既有 /admin/strm/accounts 接口，不需要新增数据表。
package service

import (
	"context"
	"crypto/sha1"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net"
	"net/http"
	"net/url"
	"regexp"
	"strconv"
	"strings"
	"sync"
	"time"

	"go.uber.org/zap"

	"github.com/truewhile/MeBox/internal/config"
	"github.com/truewhile/MeBox/internal/model"
	"github.com/truewhile/MeBox/internal/repository"
)

// embyRemoteHTTPTimeout 远程 Emby 常规 API 请求超时（流式代理不在此列）。
const embyRemoteHTTPTimeout = 15 * time.Second

// embyRemoteViewsBudget 是网页端聚合远程媒体库时的总时间预算。
//
// 上游 Emby 整体不可用时（典型表现：Cloudflare 522，连接卡住近 20 秒），
// 首页 /api/libraries 会被同步阻塞，而前端 axios 30 秒就放弃，于是一个挂掉的
// 远端会把整个首页拖成加载失败。这里给聚合调用一个硬预算：超时即降级为
// 「只返回本地库」，把首屏确定性地控制在几秒内。
var embyRemoteViewsBudget = 5 * time.Second

// embyRemoteViewsFailureTTL 是远程 Views 拉取失败后的负缓存时长。
//
// 失败结果也缓存一小段时间，避免每个请求都重新等满预算（首页每次刷新、
// 每个并发客户端都会各打一次）。时间很短，远端恢复后最多 30 秒即可自动重试。
var embyRemoteViewsFailureTTL = 30 * time.Second

// errRemoteViewsRecentlyFailed 表示远程 Emby 刚失败过，当前处于负缓存窗口。
var errRemoteViewsRecentlyFailed = errors.New("远程 Emby 暂时不可用（近期请求失败，稍后自动重试）")

// embyRemoteUA 桌面浏览器 UA：远程 Emby 前方若有 Cloudflare/WAF 会拦截
// Go-http-client 等非浏览器 UA（403 error code: 1010），必须伪装浏览器。
const embyRemoteUA = "Mozilla/5.0 (Windows NT 10.0; Win64; x64) AppleWebKit/537.36 (KHTML, like Gecko) Chrome/124.0 Safari/537.36"

// embyRemoteTransport 统一给远程请求注入浏览器 UA。
type embyRemoteTransport struct {
	base http.RoundTripper
}

func (t *embyRemoteTransport) RoundTrip(req *http.Request) (*http.Response, error) {
	if strings.TrimSpace(req.Header.Get("User-Agent")) == "" {
		req.Header.Set("User-Agent", embyRemoteUA)
	}
	return t.base.RoundTrip(req)
}

// EmbyRemoteConfig 是一个远程 Emby 账号的解密配置。
type EmbyRemoteConfig struct {
	BaseURL      string           // 当前生效线路地址（http://host:8096，无需 /emby 后缀）
	Lines        []EmbyRemoteLine // 全部线路，按优先级排列
	ActiveLine   int              // 当前生效线路下标
	Username     string
	Password     string
	Token        string // api_key（手动填写或自动认证获得）
	RemoteUserID string // 远程用户 Id（自动认证后回填）
	ProxyPlay    bool   // true=播放流量经 MeBox 反向代理；false=客户端直连远程
}

// EmbyRemoteService 提供对远程 Emby 服务器的读写封装。
type EmbyRemoteService struct {
	cfg    *config.Config
	log    *zap.Logger
	repo   *repository.Container
	crypto *CryptoService
	http   *http.Client
	stream *http.Client // 流式代理专用（视频/字幕），无整体 Timeout
	cache  *RuntimeCacheService

	personMu     sync.RWMutex
	personImages map[string]embyRemotePersonImageRef

	// imageTagMu 保护 imageTags：远程条目图片标签缓存，键为
	// imageTagKey(accountID, remoteID, imageType)。它让图片 URL 带上远端
	// ImageTags，从而在远端换图后让本地磁盘缓存与客户端缓存一起失效
	// （没有它时 URL 恒定，缩略图会永久停留在旧版本）。
	imageTagMu sync.RWMutex
	imageTags  map[string]string

	// remoteGate 是发往远程 Emby 的并发闸门。第三方客户端刷新首页时会为每个
	// 远程媒体库各请求一次 /Items/Latest，挂着几十个库就是几十路并发（生产环境
	// 实测 50 路同时打进来，单个请求被拖到 5s+）。限制在途请求数后单个请求的
	// 等待时间反而下降，也不会把 2C 小机和对方服务器一起打满。
	//
	// nil 表示不限流（测试直接构造结构体时走这条路）。
	remoteGate chan struct{}
}

// embyRemoteConcurrencyLimit 是同时发往远程 Emby 的请求数上限。
const embyRemoteConcurrencyLimit = 8

// enterRemoteGate 取得一个远程请求名额，返回释放函数。未配置闸门时返回空操作。
func (r *EmbyRemoteService) enterRemoteGate(ctx context.Context) (func(), error) {
	if r == nil || r.remoteGate == nil {
		return func() {}, nil
	}
	select {
	case r.remoteGate <- struct{}{}:
		return func() { <-r.remoteGate }, nil
	case <-ctx.Done():
		return nil, ctx.Err()
	}
}

// fetchRemoteBody 在并发闸门内发起请求并读完响应体，返回状态码与字节。
func (r *EmbyRemoteService) fetchRemoteBody(ctx context.Context, req *http.Request, path string) (int, []byte, error) {
	release, err := r.enterRemoteGate(ctx)
	if err != nil {
		return 0, nil, err
	}
	defer release()
	resp, err := r.http.Do(req)
	if err != nil {
		return 0, nil, redactSensitiveError(fmt.Errorf("请求远程 Emby 失败: %w", err))
	}
	defer resp.Body.Close()
	// 读 8MB+1 以区分"刚好 8MB"与"被截断"：截断的 JSON 会让
	// Unmarshal 报 unexpected end，难以定位；这里显式报错。
	data, readErr := io.ReadAll(io.LimitReader(resp.Body, (8<<20)+1))
	if readErr != nil {
		return resp.StatusCode, nil, readErr
	}
	if len(data) > 8<<20 {
		return resp.StatusCode, data, fmt.Errorf("远程 Emby 响应超过 8MB 上限（路径 %s）：请减小分页或 Fields 字段", path)
	}
	return resp.StatusCode, data, nil
}

type embyRemotePersonImageRef struct {
	accountID string
	remoteID  string
}

// embyRemoteMaxImageTags 限制图片标签映射的条目数，避免长期运行后无界增长。
const embyRemoteMaxImageTags = 20000

// NewEmbyRemoteService 构造远程 Emby 聚合服务。
func NewEmbyRemoteService(cfg *config.Config, log *zap.Logger, repo *repository.Container, crypto *CryptoService) *EmbyRemoteService {
	return &EmbyRemoteService{
		cfg:    cfg,
		log:    log,
		repo:   repo,
		crypto: crypto,
		http: &http.Client{
			Timeout:   embyRemoteHTTPTimeout,
			Transport: &embyRemoteTransport{base: http.DefaultTransport},
		},
		// 流式代理必须用无整体 Timeout 的 client：http.Client.Timeout
		// 覆盖整个响应体读取过程，15s 的常规超时会让代理播放播到
		// 15 秒整被掐断。生命周期由请求 ctx 控制。
		stream: &http.Client{
			Transport: &embyRemoteTransport{base: http.DefaultTransport},
		},
		remoteGate: make(chan struct{}, embyRemoteConcurrencyLimit),
	}
}

func (r *EmbyRemoteService) SetRuntimeCache(cache *RuntimeCacheService) *EmbyRemoteService {
	if r != nil {
		r.cache = cache
	}
	return r
}

func (r *EmbyRemoteService) remoteMediaCacheTTL() time.Duration {
	seconds := 15
	if r != nil && r.cfg != nil && r.cfg.Cache.MediaTTLSeconds > 0 {
		seconds = r.cfg.Cache.MediaTTLSeconds
	}
	return time.Duration(seconds) * time.Second
}

func (r *EmbyRemoteService) remoteCacheKey(parts ...string) string {
	sum := sha1.Sum([]byte(strings.Join(parts, "|")))
	return "media:embyremote:" + hex.EncodeToString(sum[:])
}

func (r *EmbyRemoteService) invalidateRemoteMediaCache(ctx context.Context) {
	if r != nil && r.cache != nil {
		r.cache.DeletePrefix(ctx, "media:embyremote:")
	}
}

// ListAccounts 返回全部启用的远程 Emby 挂载账号。
func (r *EmbyRemoteService) ListAccounts(ctx context.Context) ([]model.StrmAccount, error) {
	accounts, err := r.repo.StrmAccount.List(ctx)
	if err != nil {
		return nil, err
	}
	out := make([]model.StrmAccount, 0, len(accounts))
	for i := range accounts {
		if accounts[i].Provider == model.StrmProviderEmbyRemote {
			out = append(out, accounts[i])
		}
	}
	return out, nil
}

// ConfiguredRemoteHosts 返回所有已配置的远程 Emby 线路的主机名/IP（去重、不含端口）。
func (r *EmbyRemoteService) ConfiguredRemoteHosts(ctx context.Context) []string {
	if r == nil || r.repo == nil || r.repo.StrmAccount == nil {
		return nil
	}
	accounts, err := r.ListAccounts(ctx)
	if err != nil || len(accounts) == 0 {
		return nil
	}
	seen := make(map[string]bool)
	var hosts []string
	for _, acct := range accounts {
		lines, _, err := r.LinesOf(&acct)
		if err != nil {
			continue
		}
		for _, line := range lines {
			u, err := url.Parse(line.URL)
			if err != nil || u.Hostname() == "" {
				continue
			}
			h := strings.ToLower(u.Hostname())
			if !seen[h] {
				seen[h] = true
				hosts = append(hosts, h)
			}
		}
	}
	return hosts
}

// findAccountByHost 返回某条线路主机名匹配 host 的启用远程 Emby 账号（无则 nil）。
func (r *EmbyRemoteService) findAccountByHost(ctx context.Context, host string) *model.StrmAccount {
	host = normalizeHostKey(host)
	if host == "" || r == nil || r.repo == nil || r.repo.StrmAccount == nil {
		return nil
	}
	accounts, err := r.ListAccounts(ctx)
	if err != nil {
		return nil
	}
	for i := range accounts {
		lines, _, err := r.LinesOf(&accounts[i])
		if err != nil {
			continue
		}
		for _, line := range lines {
			u, err := url.Parse(line.URL)
			if err != nil {
				continue
			}
			if normalizeHostKey(u.Hostname()) == host {
				return &accounts[i]
			}
		}
	}
	return nil
}

// normalizeHostKey 去掉端口并小写化，便于主机名字符串比较。
func normalizeHostKey(host string) string {
	host = strings.ToLower(strings.TrimSpace(host))
	if host == "" {
		return ""
	}
	if h, _, err := net.SplitHostPort(host); err == nil {
		return strings.ToLower(strings.TrimSpace(h))
	}
	return host
}

// RemoteEmbyImageTokenForHost 返回图片代理回源某个远程 Emby 主机所需的当前
// api_key。host 不属于任何已配置账号时返回 ok=false。
func (r *EmbyRemoteService) RemoteEmbyImageTokenForHost(ctx context.Context, host string) (string, bool) {
	if r == nil || r.repo == nil {
		return "", false
	}
	acct := r.findAccountByHost(ctx, host)
	if acct == nil {
		return "", false
	}
	cfg, err := r.configOf(acct)
	if err != nil || strings.TrimSpace(cfg.Token) == "" {
		return "", false
	}
	return cfg.Token, true
}

// RefreshRemoteEmbyImageTokenForHost 强制用用户名/密码重新登录拥有该主机的账号
// 并持久化新 token，供图片代理在上游 401 时自愈。仅配置了 api_key、没有登录
// 凭据的账号无法自动刷新，返回错误由调用方按原失败处理。
func (r *EmbyRemoteService) RefreshRemoteEmbyImageTokenForHost(ctx context.Context, host string) (string, error) {
	if r == nil || r.repo == nil {
		return "", errors.New("远程 Emby 服务不可用")
	}
	acct := r.findAccountByHost(ctx, host)
	if acct == nil {
		return "", fmt.Errorf("未找到主机 %s 对应的远程 Emby 账号", host)
	}
	cfg, err := r.configOf(acct)
	if err != nil {
		return "", err
	}
	if strings.TrimSpace(cfg.Username) == "" || strings.TrimSpace(cfg.Password) == "" {
		return "", errors.New("远程 Emby 账号未配置用户名/密码，无法自动刷新 api_key")
	}
	cfg.Token = "" // 强制走登录流程，忽略已失效的 api_key
	if err := r.ensureToken(ctx, acct, cfg); err != nil {
		return "", err
	}
	return cfg.Token, nil
}

// AccountByID 按 ID 查找远程 Emby 挂载账号（不存在或类型不符返回 nil）。
func (r *EmbyRemoteService) AccountByID(ctx context.Context, id string) *model.StrmAccount {
	if strings.TrimSpace(id) == "" {
		return nil
	}
	acct, err := r.repo.StrmAccount.FindByID(ctx, id)
	if err != nil || acct == nil {
		return nil
	}
	if acct.Provider != model.StrmProviderEmbyRemote || !acct.Enabled {
		return nil
	}
	return acct
}

// ─── 媒体库挂载管理 ─────────────────────────────────────────────────────────────

// ListMounts 返回全部挂载。
func (r *EmbyRemoteService) ListMounts(ctx context.Context) ([]model.EmbyMount, error) {
	return r.repo.EmbyMount.List(ctx)
}

// ListMountsByAccount 返回指定账号的挂载。
func (r *EmbyRemoteService) ListMountsByAccount(ctx context.Context, accountID string) ([]model.EmbyMount, error) {
	return r.repo.EmbyMount.ListByAccountID(ctx, accountID)
}

// MountByID 按 ID 查挂载。
func (r *EmbyRemoteService) MountByID(ctx context.Context, id string) (*model.EmbyMount, error) {
	return r.repo.EmbyMount.FindByID(ctx, id)
}

// CreateMount 创建一个挂载（校验账号类型与远程 View 编号）。
func (r *EmbyRemoteService) CreateMount(ctx context.Context, m *model.EmbyMount) (*model.EmbyMount, error) {
	if strings.TrimSpace(m.AccountID) == "" || strings.TrimSpace(m.RemoteViewID) == "" {
		return nil, errors.New("缺少账号或远程媒体库")
	}
	if r.AccountByID(ctx, m.AccountID) == nil {
		return nil, errors.New("远程 Emby 账号不存在或已禁用")
	}
	if err := r.repo.EmbyMount.Create(ctx, m); err != nil {
		return nil, err
	}
	r.invalidateRemoteMediaCache(ctx)
	return m, nil
}

// CreateMounts 批量创建挂载（幂等：已存在的远程库自动跳过）。
func (r *EmbyRemoteService) CreateMounts(ctx context.Context, mounts []*model.EmbyMount) (int, error) {
	if len(mounts) == 0 {
		return 0, nil
	}
	existing, err := r.repo.EmbyMount.ListByAccountID(ctx, mounts[0].AccountID)
	if err != nil {
		return 0, err
	}
	have := make(map[string]bool, len(existing))
	for _, e := range existing {
		have[e.RemoteViewID] = true
	}
	fresh := make([]*model.EmbyMount, 0, len(mounts))
	for _, m := range mounts {
		if m == nil || have[m.RemoteViewID] {
			continue
		}
		fresh = append(fresh, m)
	}
	if len(fresh) == 0 {
		return 0, nil
	}
	if err := r.repo.EmbyMount.CreateInBatches(ctx, fresh, 50); err != nil {
		return 0, err
	}
	r.invalidateRemoteMediaCache(ctx)
	return len(fresh), nil
}

// UpdateMount 更新挂载（名称 / 代理 / 启用）。
func (r *EmbyRemoteService) UpdateMount(ctx context.Context, id string, m *model.EmbyMount) (*model.EmbyMount, error) {
	existing, err := r.repo.EmbyMount.FindByID(ctx, id)
	if err != nil || existing == nil {
		return nil, errNotFoundOr(err, "挂载不存在")
	}
	existing.Name = strings.TrimSpace(m.Name)
	existing.ProxyPlay = m.ProxyPlay
	existing.Enabled = m.Enabled
	if err := r.repo.EmbyMount.Update(ctx, existing); err != nil {
		return nil, err
	}
	r.invalidateRemoteMediaCache(ctx)
	return existing, nil
}

// DeleteMount 删除挂载。
func (r *EmbyRemoteService) DeleteMount(ctx context.Context, id string) error {
	err := r.repo.EmbyMount.Delete(ctx, id)
	if err == nil {
		r.invalidateRemoteMediaCache(ctx)
	}
	return err
}

// SetMountsEnabled 批量启用/停用某账号下的全部挂载。
//
// 账号整体不可用时（远端宕机、线路全挂），管理员可以一键把所有挂载从媒体库
// 中摘掉：网页端 /api/libraries 不再为该账号发起任何远程请求，首页恢复秒开；
// 远端恢复后再一键启用即可，挂载配置和播放设置都不丢。
func (r *EmbyRemoteService) SetMountsEnabled(ctx context.Context, accountID string, enabled bool) (int64, error) {
	affected, err := r.repo.EmbyMount.SetEnabledByAccountID(ctx, accountID, enabled)
	if err != nil {
		return 0, err
	}
	// 启停会改变可见库集合，顺手清掉远程元数据缓存（含 Views 失败负缓存），
	// 让下一次请求立刻按新状态重新探测，而不是继续吃 30 秒的负缓存。
	r.invalidateRemoteMediaCache(ctx)
	return affected, nil
}

// ReorderMounts 批量重排挂载媒体库顺序。
func (r *EmbyRemoteService) ReorderMounts(ctx context.Context, ids []string) error {
	if len(ids) == 0 {
		return nil
	}
	if err := r.repo.EmbyMount.SetSortOrder(ctx, ids); err != nil {
		return err
	}
	r.invalidateRemoteMediaCache(ctx)
	return nil
}

// FullMountAccount 把账号的全部远程媒体库（View）挂载进来（幂等，已存在跳过）。
func (r *EmbyRemoteService) FullMountAccount(ctx context.Context, acct *model.StrmAccount, proxyPlayDefault bool) (int, error) {
	views, err := r.RemoteViews(ctx, acct)
	if err != nil {
		return 0, err
	}
	mounts := make([]*model.EmbyMount, 0, len(views))
	for _, v := range views {
		viewID := remoteItemString(v, "Id")
		if viewID == "" {
			continue
		}
		mounts = append(mounts, &model.EmbyMount{
			AccountID:      acct.ID,
			RemoteViewID:   viewID,
			RemoteViewName: remoteItemString(v, "Name"),
			CollectionType: remoteItemString(v, "CollectionType"),
			ProxyPlay:      proxyPlayDefault,
			Enabled:        true,
		})
	}
	return r.CreateMounts(ctx, mounts)
}

// ResolveMount 按伪装 ID 的第一段（挂载 ID）解析挂载与其所属账号。
// 远程条目/媒体库的伪装 ID 格式：embyremote~{mountID}~{remoteID}。
func (r *EmbyRemoteService) ResolveMount(ctx context.Context, mountID string) (*model.EmbyMount, *model.StrmAccount, error) {
	mount, err := r.repo.EmbyMount.FindByID(ctx, mountID)
	if err != nil || mount == nil || !mount.Enabled {
		return nil, nil, errors.New("挂载不存在或已禁用")
	}
	acct := r.AccountByID(ctx, mount.AccountID)
	if acct == nil {
		return nil, nil, errors.New("远程 Emby 账号不存在或已禁用")
	}
	return mount, acct, nil
}

// AutoSeedMounts 兼容迁移：已有 emby_remote 账号但没有任何挂载时，自动把
// 其全部媒体库挂载进来（代理沿用账号旧配置），保证旧部署升级后媒体库不消失。
// 幂等：每个账号只在挂载数为 0 时执行一次。
func (r *EmbyRemoteService) AutoSeedMounts(ctx context.Context) {
	accounts, err := r.ListAccounts(ctx)
	if err != nil || len(accounts) == 0 {
		return
	}
	for i := range accounts {
		acct := &accounts[i]
		count, err := r.repo.EmbyMount.CountByAccountID(ctx, acct.ID)
		if err != nil || count > 0 {
			continue
		}
		cfg, cfgErr := r.configOf(acct)
		if cfgErr != nil {
			continue
		}
		n, seedErr := r.FullMountAccount(ctx, acct, cfg.ProxyPlay)
		if seedErr != nil {
			if r.log != nil {
				r.log.Warn("auto-seed emby mounts failed",
					zap.String("account", acct.Name), zap.Error(seedErr))
			}
		} else if n > 0 {
			if r.log != nil {
				r.log.Info("auto-seeded emby mounts",
					zap.String("account", acct.Name), zap.Int("mounts", n))
			}
		}
	}
}

// remoteConfigWithToken 解密账号配置并确保已有可用凭据（首次请求自动认证并
// 回写 token 与 remote_user_id，等价于管理端「测试连接」），保证后续构造的
// /Users/{userId} 路径使用远程真实用户 GUID，而不是未认证兜底的 "0"。
func (r *EmbyRemoteService) remoteConfigWithToken(ctx context.Context, acct *model.StrmAccount) (*EmbyRemoteConfig, error) {
	cfg, err := r.configOf(acct)
	if err != nil {
		return nil, err
	}
	if err := r.ensureToken(ctx, acct, cfg); err != nil {
		return nil, err
	}
	// api_key 直连（未配用户名/密码）的账号认证步骤不会回填用户 ID；此时用
	// api_key 拉一次用户列表取真实用户 ID 并回写，避免 /Users/{uid} 请求路径
	// 落回兜底 "0" 被远程 Emby 拒绝（Unrecognized Guid format）。
	if strings.TrimSpace(cfg.RemoteUserID) == "" {
		r.resolveRemoteUserID(ctx, acct, cfg)
	}
	return cfg, nil
}

// resolveRemoteUserID 用已有 api_key 拉远程用户列表，把首个用户 ID 回写账号
// 配置（取不到时静默跳过，保持兜底行为不变）。
func (r *EmbyRemoteService) resolveRemoteUserID(ctx context.Context, acct *model.StrmAccount, cfg *EmbyRemoteConfig) {
	if acct == nil || cfg == nil || strings.TrimSpace(cfg.Token) == "" || strings.TrimSpace(cfg.RemoteUserID) != "" {
		return
	}
	q := url.Values{"api_key": {cfg.Token}}
	var users []map[string]any
	if err := r.doGet(ctx, acct, cfg, "/Users", q, &users); err != nil || len(users) == 0 {
		return
	}
	uid := strings.TrimSpace(remoteItemString(users[0], "Id"))
	if uid == "" {
		return
	}
	cfg.RemoteUserID = uid
	_ = r.updateAccountConfig(ctx, acct, func(raw map[string]string) {
		raw["remote_user_id"] = uid
	})
}

// CleanupOrphanMounts 清理账号已删除的残留挂载（老版本删除账号未级联），
// 避免挂载计数/列表出现永远清不掉的孤儿数据。
func (r *EmbyRemoteService) CleanupOrphanMounts(ctx context.Context) {
	n, err := r.repo.EmbyMount.DeleteOrphans(ctx)
	if err != nil {
		if r.log != nil {
			r.log.Warn("cleanup orphan emby mounts failed", zap.Error(err))
		}
		return
	}
	if n > 0 {
		r.invalidateRemoteMediaCache(ctx)
		if r.log != nil {
			r.log.Info("cleaned up orphan emby mounts", zap.Int64("mounts", n))
		}
	}
}

// configOf 解密账号配置。
func (r *EmbyRemoteService) configOf(acct *model.StrmAccount) (*EmbyRemoteConfig, error) {
	raw := map[string]string{}
	if acct != nil && strings.TrimSpace(acct.Config) != "" {
		if err := json.Unmarshal([]byte(acct.Config), &raw); err != nil {
			return nil, fmt.Errorf("decode emby account config: %w", err)
		}
	}
	lines, activeLine, err := ParseEmbyRemoteLines(raw)
	if err != nil {
		return nil, err
	}
	cfg := &EmbyRemoteConfig{
		BaseURL:      lines[activeLine].URL,
		Lines:        lines,
		ActiveLine:   activeLine,
		Username:     strings.TrimSpace(raw["username"]),
		Password:     r.crypto.Decrypt(raw["password"]),
		Token:        firstNonEmptyStr(r.crypto.Decrypt(raw["api_key"]), r.crypto.Decrypt(raw["token"])),
		RemoteUserID: strings.TrimSpace(raw["remote_user_id"]),
		ProxyPlay:    parseBoolSetting(raw["proxy_play"], false),
	}
	if cfg.BaseURL == "" {
		return nil, errors.New("缺少 Emby 地址")
	}
	return cfg, nil
}

func firstNonEmptyStr(values ...string) string {
	for _, v := range values {
		if strings.TrimSpace(v) != "" {
			return v
		}
	}
	return ""
}

// embyBase 把地址规范为不带尾部斜杠的 /emby 根。
func (r *EmbyRemoteService) embyBase(cfg *EmbyRemoteConfig) string {
	base := strings.TrimRight(cfg.BaseURL, "/")
	if !strings.HasSuffix(base, "/emby") {
		base += "/emby"
	}
	return base
}

// ensureToken 返回可用的 api_key：已有则直接用；否则用用户名/密码认证并回写
// 数据库（自动获得的 token 与 remote_user_id 会加密保存在账号配置里）。
func (r *EmbyRemoteService) ensureToken(ctx context.Context, acct *model.StrmAccount, cfg *EmbyRemoteConfig) error {
	if strings.TrimSpace(cfg.Token) != "" {
		return nil
	}
	if strings.TrimSpace(cfg.Username) == "" || strings.TrimSpace(cfg.Password) == "" {
		return errors.New("缺少 Emby 凭据：请填写 api_key 或 用户名/密码")
	}
	var lastErr error
	for _, lineIdx := range r.lineOrder(cfg) {
		lineCfg := r.withLine(cfg, lineIdx)
		err := r.ensureTokenOnLine(ctx, acct, lineCfg)
		if err == nil {
			cfg.Token = lineCfg.Token
			cfg.RemoteUserID = lineCfg.RemoteUserID
			cfg.BaseURL = lineCfg.BaseURL
			r.adoptWorkingLine(ctx, acct, cfg, lineIdx)
			return r.persistToken(ctx, acct, cfg)
		}
		lastErr = err
		if !isEmbyLineFailoverError(err) {
			return err
		}
	}
	if lastErr != nil {
		return lastErr
	}
	return errors.New("Emby 线路认证失败")
}

func (r *EmbyRemoteService) ensureTokenOnLine(ctx context.Context, acct *model.StrmAccount, cfg *EmbyRemoteConfig) error {
	body, _ := json.Marshal(map[string]string{"Username": cfg.Username, "Pw": cfg.Password})
	endpoint := r.embyBase(cfg) + "/Users/AuthenticateByName"
	req, err := http.NewRequestWithContext(ctx, http.MethodPost, endpoint, strings.NewReader(string(body)))
	if err != nil {
		return err
	}
	req.Header.Set("Content-Type", "application/json")
	req.Header.Set("X-Emby-Authorization", `MediaBrowser Client="MeBox", Device="MeBox-Federated", DeviceId="mebox-federated", Version="1.0"`)
	resp, err := r.http.Do(req)
	if err != nil {
		return redactSensitiveError(fmt.Errorf("连接远程 Emby 失败: %w", err))
	}
	defer resp.Body.Close()
	if resp.StatusCode >= 300 {
		data, _ := io.ReadAll(io.LimitReader(resp.Body, 512))
		return redactSensitiveError(fmt.Errorf("远程 Emby 登录失败(%d): %s", resp.StatusCode, strings.TrimSpace(string(data))))
	}
	var login struct {
		AccessToken string `json:"AccessToken"`
		User        struct {
			Id string `json:"Id"`
		} `json:"User"`
	}
	if err := json.NewDecoder(resp.Body).Decode(&login); err != nil {
		return err
	}
	if strings.TrimSpace(login.AccessToken) == "" {
		return errors.New("远程 Emby 未返回 AccessToken")
	}
	cfg.Token = login.AccessToken
	if login.User.Id != "" {
		cfg.RemoteUserID = login.User.Id
	}
	return nil
}

// acctCfgMu 序列化对账号 Config 的读-改-写。并发请求若各自基于请求开始
// 时的快照做整包覆盖，会互相丢失更新（刚持久化的 token / active_line 被
// 旧快照覆盖回去）。
var acctCfgMu sync.Mutex

// updateAccountConfig 在互斥下重读账号最新 Config，应用 mutate 后写回，
// 并同步调用方持有的 acct 快照。
func (r *EmbyRemoteService) updateAccountConfig(ctx context.Context, acct *model.StrmAccount, mutate func(raw map[string]string)) error {
	if acct == nil || r.repo == nil {
		return nil
	}
	acctCfgMu.Lock()
	defer acctCfgMu.Unlock()
	raw := map[string]string{}
	if fresh, err := r.repo.StrmAccount.FindByID(ctx, acct.ID); err == nil && fresh != nil {
		acct.Config = fresh.Config // 以 DB 最新值为基线，避免覆盖并发写入
	}
	if strings.TrimSpace(acct.Config) != "" {
		_ = json.Unmarshal([]byte(acct.Config), &raw)
	}
	if mutate != nil {
		mutate(raw)
	}
	data, err := json.Marshal(raw)
	if err != nil {
		return err
	}
	acct.Config = string(data)
	return r.repo.StrmAccount.Update(ctx, acct)
}

// persistToken 把认证得到的 token / user id 加密写回账号配置（下次请求免登录）。
func (r *EmbyRemoteService) persistToken(ctx context.Context, acct *model.StrmAccount, cfg *EmbyRemoteConfig) error {
	if acct == nil {
		return nil
	}
	return r.updateAccountConfig(ctx, acct, func(raw map[string]string) {
		raw["api_key"] = r.crypto.Encrypt(cfg.Token)
		raw["remote_user_id"] = cfg.RemoteUserID
		if strings.TrimSpace(raw["username"]) == "" {
			raw["username"] = cfg.Username
		}
	})
}

// doGet 向远程 Emby 发起带 api_key 的 GET，把响应 JSON 解码到 out。
// 401 时自动重认证一次再重试（凭据过期场景）。连接失败时按线路优先级自动切换。
func (r *EmbyRemoteService) doGet(ctx context.Context, acct *model.StrmAccount, cfg *EmbyRemoteConfig, path string, q url.Values, out any) error {
	var lastErr error
	for _, lineIdx := range r.lineOrder(cfg) {
		lineCfg := r.withLine(cfg, lineIdx)
		err := r.doGetOnLine(ctx, acct, cfg, lineCfg, path, q, out)
		if err == nil {
			r.adoptWorkingLine(ctx, acct, cfg, lineIdx)
			return nil
		}
		lastErr = err
		if !isEmbyLineFailoverError(err) {
			return err
		}
	}
	if lastErr != nil {
		if r.log != nil && acct != nil {
			fields := []zap.Field{
				zap.String("account", acct.Name),
				zap.String("path", path),
				zap.Error(redactSensitiveError(lastErr)),
			}
			if errors.Is(lastErr, context.Canceled) {
				r.log.Debug("remote emby request canceled", fields...)
			} else {
				r.log.Warn("remote emby request failed", fields...)
			}
		}
		return lastErr
	}
	return errors.New("远程 Emby 请求失败")
}

func (r *EmbyRemoteService) doGetOnLine(ctx context.Context, acct *model.StrmAccount, master *EmbyRemoteConfig, cfg *EmbyRemoteConfig, path string, q url.Values, out any) error {
	for attempt := 0; attempt < 2; attempt++ {
		if strings.TrimSpace(cfg.Token) == "" {
			if err := r.ensureTokenOnLine(ctx, acct, cfg); err != nil {
				return err
			}
			master.Token = cfg.Token
			master.RemoteUserID = cfg.RemoteUserID
		}
		endpoint := r.embyBase(cfg) + path
		if q != nil {
			endpoint += "?" + q.Encode()
		} else {
			endpoint += "?api_key=" + url.QueryEscape(cfg.Token)
		}
		req, err := http.NewRequestWithContext(ctx, http.MethodGet, endpoint, nil)
		if err != nil {
			return err
		}
		req.Header.Set("X-Emby-Token", cfg.Token)
		status, data, err := r.fetchRemoteBody(ctx, req, path)
		if err != nil {
			return err
		}
		if status == http.StatusUnauthorized && attempt == 0 {
			// 401：只清当前线路的内存 token 并立即重认证；不先删 DB 里的
			// api_key——纯 api_key 账号删除后无法再认证，一次线路误报就会
			// 把账号“砖化”。重认证成功后把新 token 写回：既让重试用上正确
			// 凭据，也避免每个后续请求都重新登录一次。
			previous := cfg.Token
			cfg.Token = ""
			if err := r.ensureTokenOnLine(ctx, acct, cfg); err != nil {
				return fmt.Errorf("认证重试失败: %w", err)
			}
			if q != nil {
				q.Set("api_key", cfg.Token)
			}
			master.Token = cfg.Token
			master.RemoteUserID = cfg.RemoteUserID
			if cfg.Token != "" && cfg.Token != previous {
				_ = r.persistToken(ctx, acct, cfg)
			}
			continue
		}
		if status >= 300 {
			return redactSensitiveError(fmt.Errorf("远程 Emby 请求失败(%d): %s", status, strings.TrimSpace(string(data))))
		}
		if out == nil {
			return nil
		}
		return json.Unmarshal(data, out)
	}
	return errors.New("远程 Emby 认证重试失败")
}

// TestConnection 连通性测试：确保地址可达且凭据有效；成功时回写自动认证信息。
func (r *EmbyRemoteService) TestConnection(ctx context.Context, acct *model.StrmAccount) error {
	cfg, err := r.configOf(acct)
	if err != nil {
		return err
	}
	if err := r.ensureToken(ctx, acct, cfg); err != nil {
		return err
	}
	var out json.RawMessage
	if err := r.doGet(ctx, acct, cfg, "/System/Info", nil, &out); err != nil {
		return err
	}
	// 连通性恢复：清掉 Views 失败负缓存与旧元数据，让下一次媒体库列表请求
	// 立即重新探测，而不是继续在负缓存窗口里显示「没有远程库」。
	r.invalidateRemoteMediaCache(ctx)
	return nil
}

// ProxyPlayOf 返回账号是否配置了播放代理（供账号列表/编辑回显）。
func (r *EmbyRemoteService) ProxyPlayOf(acct *model.StrmAccount) (bool, error) {
	cfg, err := r.configOf(acct)
	if err != nil {
		return false, err
	}
	return cfg.ProxyPlay, nil
}

// ─── 元数据 / 目录聚合 ─────────────────────────────────────────────────────────

// RemoteViews 拉取远程媒体库（View）列表，返回远程原始 view map（未重写）。
//
// 失败时写入短时负缓存：远程整站不可用时，避免每次首页刷新都重新等满超时。
func (r *EmbyRemoteService) RemoteViews(ctx context.Context, acct *model.StrmAccount) ([]map[string]any, error) {
	if acct == nil {
		return nil, errors.New("缺少远程 Emby 账号")
	}
	failKey := r.remoteCacheKey("views-fail", acct.ID)
	var failed bool
	if r.cache != nil && r.cache.GetJSON(ctx, failKey, &failed) && failed {
		return nil, errRemoteViewsRecentlyFailed
	}
	views, err := r.remoteViewsUncached(ctx, acct)
	if err != nil {
		// 客户端主动断开（切换页面 / 关标签）不算上游故障，不能让它把
		// 负缓存窗口写进去，否则正常用户会被别人的一次取消拖慢 30 秒。
		if r.cache != nil && !errors.Is(err, context.Canceled) {
			r.cache.SetJSON(ctx, failKey, true, embyRemoteViewsFailureTTL)
		}
		return nil, err
	}
	if r.cache != nil {
		r.cache.SetJSON(ctx, failKey, false, embyRemoteViewsFailureTTL)
	}
	return views, nil
}

// remoteViewsUncached 是 RemoteViews 的实际拉取逻辑（含正常结果缓存）。
func (r *EmbyRemoteService) remoteViewsUncached(ctx context.Context, acct *model.StrmAccount) ([]map[string]any, error) {
	cfg, err := r.remoteConfigWithToken(ctx, acct)
	if err != nil {
		return nil, err
	}
	cacheKey := r.remoteCacheKey("views", acct.ID, r.remoteUserID(cfg))
	var cached []map[string]any
	if r.cache != nil && r.cache.GetJSON(ctx, cacheKey, &cached) {
		return cached, nil
	}
	q := url.Values{"api_key": {cfg.Token}}
	var body struct {
		Items []map[string]any `json:"Items"`
	}
	if err := r.doGet(ctx, acct, cfg, "/Users/"+url.PathEscape(r.remoteUserID(cfg))+"/Views", q, &body); err != nil {
		return nil, err
	}
	if body.Items == nil {
		body.Items = []map[string]any{}
	}
	if r.cache != nil {
		r.cache.SetJSON(ctx, cacheKey, body.Items, r.remoteMediaCacheTTL())
	}
	return body.Items, nil
}

func (r *EmbyRemoteService) remoteUserID(cfg *EmbyRemoteConfig) string {
	if strings.TrimSpace(cfg.RemoteUserID) != "" {
		return cfg.RemoteUserID
	}
	return "0" // 未认证出的兜底：部分 Emby 接受 0 代表管理员
}

// RemoteItems 向远程 Emby 转发 /Items 浏览/搜索请求，返回重写后的响应载荷。
// p 的分页/排序/过滤参数原样转发，分页语义完全由远程承接。
func (r *EmbyRemoteService) RemoteItems(ctx context.Context, mount *model.EmbyMount, acct *model.StrmAccount, p ItemsParams) (map[string]any, error) {
	cfg, err := r.remoteConfigWithToken(ctx, acct)
	if err != nil {
		return nil, err
	}
	_, remoteParent, _ := DecodeEmbyRemoteID(p.ParentID)
	q := url.Values{}
	if remoteParent != "" {
		q.Set("ParentId", remoteParent)
	}
	q.Set("UserId", r.remoteUserID(cfg))
	q.Set("Limit", strconv.Itoa(p.Limit))
	q.Set("StartIndex", strconv.Itoa(p.StartIndex))
	if p.SearchTerm != "" {
		q.Set("SearchTerm", p.SearchTerm)
	}
	if p.Recursive {
		q.Set("Recursive", "true")
	}
	if p.SortBy != "" {
		q.Set("SortBy", p.SortBy)
	}
	if p.SortOrder != "" {
		q.Set("SortOrder", p.SortOrder)
	}
	if len(p.IncludeItemTypes) > 0 {
		q.Set("IncludeItemTypes", strings.Join(p.IncludeItemTypes, ","))
	}
	if len(p.Filters) > 0 {
		q.Set("Filters", strings.Join(p.Filters, ","))
	}
	path := "/Users/" + url.PathEscape(r.remoteUserID(cfg)) + "/Items"
	var out map[string]any
	if err := r.doGet(ctx, acct, cfg, path, q, &out); err != nil {
		return nil, err
	}
	if out == nil {
		out = map[string]any{"Items": []any{}, "TotalRecordCount": 0, "StartIndex": p.StartIndex}
	}
	RewriteEmbyRemoteIDs(out, mount.ID)
	return out, nil
}

// RemoteSearchMount 对单个挂载的媒体库执行全局搜索（ParentId=挂载的远程库，
// Recursive 返回库内全部命中），结果归属明确可直接伪装。
func (r *EmbyRemoteService) RemoteSearchMount(ctx context.Context, mount *model.EmbyMount, acct *model.StrmAccount, p ItemsParams) (map[string]any, error) {
	cfg, err := r.remoteConfigWithToken(ctx, acct)
	if err != nil {
		return nil, err
	}
	q := url.Values{}
	q.Set("ParentId", mount.RemoteViewID)
	q.Set("Recursive", "true")
	q.Set("SearchTerm", p.SearchTerm)
	q.Set("UserId", r.remoteUserID(cfg))
	q.Set("Limit", strconv.Itoa(p.Limit))
	q.Set("StartIndex", strconv.Itoa(p.StartIndex))
	if p.SortBy != "" {
		q.Set("SortBy", p.SortBy)
	}
	if p.SortOrder != "" {
		q.Set("SortOrder", p.SortOrder)
	}
	if len(p.IncludeItemTypes) > 0 {
		q.Set("IncludeItemTypes", strings.Join(p.IncludeItemTypes, ","))
	}
	var out map[string]any
	if err := r.doGet(ctx, acct, cfg, "/Users/"+url.PathEscape(r.remoteUserID(cfg))+"/Items", q, &out); err != nil {
		return nil, err
	}
	if out == nil {
		out = map[string]any{"Items": []any{}, "TotalRecordCount": 0}
	}
	RewriteEmbyRemoteIDs(out, mount.ID)
	return out, nil
}

// RemoteItem 拉取远程单条目详情（含响应的重写）。
func (r *EmbyRemoteService) RemoteItem(ctx context.Context, mount *model.EmbyMount, acct *model.StrmAccount, remoteID string) (map[string]any, error) {
	cacheKey := ""
	if r != nil && r.cache != nil && mount != nil && remoteID != "" {
		cacheKey = r.remoteCacheKey("item", mount.ID, remoteID)
		var cached map[string]any
		if r.cache.GetJSON(ctx, cacheKey, &cached) && len(cached) > 0 {
			r.rememberRemotePeople(mount, cached)
			r.rememberRemoteImageTags(embyRemoteAccountID(acct), cached)
			return cached, nil
		}
	}
	cfg, err := r.remoteConfigWithToken(ctx, acct)
	if err != nil {
		return nil, err
	}
	path := "/Users/" + url.PathEscape(r.remoteUserID(cfg)) + "/Items/" + url.PathEscape(remoteID)
	q := url.Values{"Fields": {"Overview,Genres,ProviderIds,People,Studios,Path,MediaStreams,MediaSources,DateCreated,PremiereDate,ProductionYear,CommunityRating,CriticRating"}}
	var out map[string]any
	if err := r.doGet(ctx, acct, cfg, path, q, &out); err != nil {
		return nil, err
	}
	r.rememberRemotePeople(mount, out)
	r.rememberRemoteImageTags(embyRemoteAccountID(acct), out)
	RewriteEmbyRemoteIDs(out, mount.ID)
	if cacheKey != "" && len(out) > 0 {
		r.cache.SetJSON(ctx, cacheKey, out, r.remoteMediaCacheTTL())
	}
	return out, nil
}

// RemoteLatest 拉取远程「最近添加」（用于 /Items/Latest 聚合）。
func (r *EmbyRemoteService) RemoteLatest(ctx context.Context, mount *model.EmbyMount, acct *model.StrmAccount, parentID string, limit int) ([]map[string]any, error) {
	cfg, err := r.remoteConfigWithToken(ctx, acct)
	if err != nil {
		return nil, err
	}
	q := url.Values{"Limit": {strconv.Itoa(limit)}}
	if parentID != "" {
		q.Set("ParentId", parentID)
	}
	q.Set("Fields", "Overview,Genres,ProviderIds,Path,SeriesPrimaryImage,DateCreated,DateLastMediaAdded,PremiereDate,ProductionYear,CommunityRating,CriticRating")
	path := "/Users/" + url.PathEscape(r.remoteUserID(cfg)) + "/Items/Latest"
	var out []map[string]any
	if err := r.doGet(ctx, acct, cfg, path, q, &out); err != nil {
		return nil, err
	}
	RewriteEmbyRemoteIDs(out, mount.ID)
	return out, nil
}

// RemoteLatestForDisplay 返回可直接展示的最新媒体条目。剧集库优先取 Series；
// 远程 Latest 只返回 Episode 时，按 SeriesId 归并，避免调用方拿到单集 ID
// 后无法在 Series 卡片列表中找到对应条目。
func (r *EmbyRemoteService) RemoteLatestForDisplay(ctx context.Context, mount *model.EmbyMount, acct *model.StrmAccount, remoteViewID string, limit int) ([]map[string]any, error) {
	if remoteCollectionLooksEpisodic(mount.CollectionType) {
		return r.RemoteLatestSeries(ctx, mount, acct, remoteViewID, limit)
	}
	items, err := r.RemoteLatest(ctx, mount, acct, remoteViewID, limit)
	if err != nil {
		return nil, err
	}
	if remoteItemsContainEpisodes(items) {
		return remoteSeriesItemsFromLatest(mount, items, limit), nil
	}
	return items, nil
}

// RemoteLatestSeries 拉取剧集库最近更新的 Series。部分 Emby 服务不支持
// DateLastContentAdded 或过滤 Series，此时回退到 Latest 并把 Episode 归并到
// 对应 Series。
//
// 使用 Recursive=true 并跳过 anime/ 等中间容器，与 RemoteSeriesCards /
// Emby 客户端列剧集方式一致。
func (r *EmbyRemoteService) RemoteLatestSeries(ctx context.Context, mount *model.EmbyMount, acct *model.StrmAccount, remoteViewID string, limit int) ([]map[string]any, error) {
	if limit <= 0 || limit > 100 {
		limit = 20
	}
	cfg, err := r.remoteConfigWithToken(ctx, acct)
	if err != nil {
		return nil, err
	}
	q := url.Values{}
	q.Set("ParentId", remoteViewID)
	q.Set("IncludeItemTypes", "Series")
	q.Set("Recursive", "true")
	q.Set("SortBy", "DateLastContentAdded")
	q.Set("SortOrder", "Descending")
	// 多取一些以便滤掉中间容器后仍够 limit。
	q.Set("Limit", strconv.Itoa(limit*4))
	q.Set("Fields", "Overview,Genres,ProviderIds,Path,RecursiveItemCount,SeriesPrimaryImage,DateCreated,DateLastMediaAdded,PremiereDate,ProductionYear,CommunityRating,CriticRating")
	var body struct {
		Items []map[string]any `json:"Items"`
	}
	if err := r.doGet(ctx, acct, cfg, "/Users/"+url.PathEscape(r.remoteUserID(cfg))+"/Items", q, &body); err == nil && len(body.Items) > 0 {
		filtered := make([]map[string]any, 0, limit)
		for _, it := range body.Items {
			name := remoteItemString(it, "Name")
			path := remoteItemString(it, "Path")
			if remoteSeriesItemLooksLikeContainer(name, path) {
				continue
			}
			filtered = append(filtered, it)
			if len(filtered) >= limit {
				break
			}
		}
		if len(filtered) > 0 {
			RewriteEmbyRemoteIDs(filtered, mount.ID)
			return filtered, nil
		}
	}

	items, err := r.RemoteLatest(ctx, mount, acct, remoteViewID, limit)
	if err != nil {
		return nil, err
	}
	return remoteSeriesItemsFromLatest(mount, items, limit), nil
}

func remoteCollectionLooksEpisodic(collectionType string) bool {
	switch strings.ToLower(strings.TrimSpace(collectionType)) {
	case "tvshows", "tv":
		return true
	default:
		return false
	}
}

func remoteItemsContainEpisodes(items []map[string]any) bool {
	for _, item := range items {
		if strings.EqualFold(strings.TrimSpace(remoteItemString(item, "Type")), "Episode") {
			return true
		}
	}
	return false
}

func remoteSeriesItemsFromLatest(mount *model.EmbyMount, items []map[string]any, limit int) []map[string]any {
	if limit <= 0 || limit > 100 {
		limit = 20
	}
	out := make([]map[string]any, 0, len(items))
	seen := make(map[string]struct{}, len(items))
	for _, item := range items {
		if len(out) >= limit {
			break
		}
		if !strings.EqualFold(strings.TrimSpace(remoteItemString(item, "Type")), "Episode") {
			id := strings.TrimSpace(remoteItemString(item, "Id"))
			if id == "" {
				continue
			}
			if _, exists := seen[id]; exists {
				continue
			}
			seen[id] = struct{}{}
			out = append(out, item)
			continue
		}

		seriesID := remoteItemSeriesID(item, mount)
		if seriesID == "" {
			continue
		}
		if _, exists := seen[seriesID]; exists {
			continue
		}
		seen[seriesID] = struct{}{}
		out = append(out, remoteSeriesPayloadFromEpisode(mount, item, seriesID))
	}
	return out
}

func remoteItemSeriesID(item map[string]any, mount *model.EmbyMount) string {
	seriesID := strings.TrimSpace(remoteItemString(item, "SeriesId"))
	if seriesID == "" {
		return ""
	}
	if _, rawID, ok := DecodeEmbyRemoteID(seriesID); ok {
		if mount == nil {
			return rawID
		}
		return EncodeEmbyRemoteID(mount.ID, rawID)
	}
	if mount == nil {
		return seriesID
	}
	return EncodeEmbyRemoteID(mount.ID, seriesID)
}

func remoteSeriesPayloadFromEpisode(mount *model.EmbyMount, episode map[string]any, seriesID string) map[string]any {
	name := strings.TrimSpace(remoteItemString(episode, "SeriesName"))
	if name == "" {
		name = strings.TrimSpace(remoteItemString(episode, "Name"))
	}
	out := map[string]any{
		"Id":   seriesID,
		"Name": name,
		"Type": "Series",
	}
	if mount != nil && strings.TrimSpace(mount.RemoteViewID) != "" {
		out["ParentId"] = EncodeEmbyRemoteID(mount.ID, mount.RemoteViewID)
	}
	if tag := strings.TrimSpace(remoteItemString(episode, "SeriesPrimaryImageTag")); tag != "" {
		out["ImageTags"] = map[string]any{"Primary": tag}
	}
	year := remoteItemInt(episode, "SeriesProductionYear")
	if year == 0 {
		year = remoteItemInt(episode, "SeriesYear")
	}
	if year == 0 {
		year = remoteItemInt(episode, "ProductionYear")
	}
	if year > 0 {
		out["ProductionYear"] = year
	}
	for _, key := range []string{"Genres", "ProviderIds", "DateLastMediaAdded", "CommunityRating", "CriticRating", "OfficialRating"} {
		if value, ok := episode[key]; ok {
			out[key] = value
		}
	}
	return out
}

// RemoteSubtitleRaw 取远程 Emby 上一条外挂字幕的原始字节（不转换）。
//
// 网页端的 /api/subtitles/:id?path= 与 /ass 端点靠本地文件系统读字幕，
// 远程条目没有本地文件（Path 是远程机器上的 /mnt/... ），必须回源远程
// Emby 取字节，否则网页播放器永远拿不到字幕（客户端直连 Emby 协议的
// 路径由 /Videos/.../Subtitles/... 提供，不受影响）。
//
// codec 是字幕格式（ass / srt / ssa / vtt），远程只认带扩展名的地址。
func (r *EmbyRemoteService) RemoteSubtitleRaw(ctx context.Context, encodedID, mediaSourceID, index, codec string, w io.Writer) error {
	if r == nil || r.repo == nil {
		return errors.New("remote subtitle unavailable")
	}
	mountID, remoteID, ok := DecodeEmbyRemoteID(encodedID)
	if !ok {
		return errors.New("invalid emby remote id")
	}
	_, acct, err := r.ResolveMount(ctx, mountID)
	if err != nil || acct == nil {
		return errors.New("emby mount or account not found")
	}
	cfg, err := r.remoteConfigWithToken(ctx, acct)
	if err != nil {
		return err
	}
	// MediaSourceId 与扩展名必须带上：远程只认
	// /Videos/{id}/{mediaSourceId}/Subtitles/{index}/Stream.{ext}。
	endpoint := r.embyBase(cfg) + "/Videos/" + url.PathEscape(remoteID)
	if msid := strings.TrimSpace(mediaSourceID); msid != "" {
		endpoint += "/" + url.PathEscape(msid)
	}
	endpoint += "/Subtitles/" + url.PathEscape(index) + "/Stream"
	if ext := strings.TrimPrefix(strings.ToLower(strings.TrimSpace(codec)), "."); ext != "" {
		endpoint += "." + ext
	}
	endpoint += "?api_key=" + url.QueryEscape(cfg.Token)
	req, err := http.NewRequestWithContext(ctx, http.MethodGet, endpoint, nil)
	if err != nil {
		return err
	}
	req.Header.Set("X-Emby-Token", cfg.Token)
	resp, err := r.stream.Do(req)
	if err != nil {
		return fmt.Errorf("连接远程 Emby 字幕流失败: %w", err)
	}
	defer resp.Body.Close()
	if resp.StatusCode >= 400 {
		return fmt.Errorf("远程 Emby 字幕流失败(%d)", resp.StatusCode)
	}
	_, err = io.Copy(w, resp.Body)
	return err
}

// RemoteSubtitleTracks 把远程 Emby 条目的字幕轨转成 MeBox 自有 API 的
// SubtitleTrack 列表（供 /api/media/:id/subtitles 使用，mebox-app 走这条）。
//
// 之前这个接口对远程条目直接返回空数组，移动端因此永远看不到远程媒体的字幕；
// 字幕作为独立请求拉取是移动端的常见做法（网页端和小幻影视走 Emby 协议，
// 由 /Videos/.../Subtitles/... 提供，不受影响）。
//
// URL 字段指向 MeBox 自己的 Emby 兼容字幕路由，客户端可直连取原始 ASS/SRT
// 字节（不做 WebVTT 转换，保留 ASS 样式）。
func (r *EmbyRemoteService) RemoteSubtitleTracks(ctx context.Context, encodedID string) ([]SubtitleTrack, error) {
	if r == nil || r.repo == nil || r.repo.EmbyMount == nil || r.repo.StrmAccount == nil {
		return []SubtitleTrack{}, nil
	}
	mountID, remoteID, ok := DecodeEmbyRemoteID(encodedID)
	if !ok {
		return nil, errors.New("invalid emby remote id")
	}
	mount, acct, err := r.ResolveMount(ctx, mountID)
	if err != nil || mount == nil || acct == nil {
		if err != nil {
			return nil, err
		}
		return nil, errors.New("emby mount or account not found")
	}
	// 复用已验通过的详情拉取：它走 /Users/{userId}/Items/{id} 且 Fields 里
	// 已包含 MediaSources/MediaStreams（远程 /Items/{id} 会直接 404）。
	_, out, err := r.remoteMediaDetailRaw(ctx, mount, acct, remoteID)
	if err != nil {
		return nil, err
	}
	if out == nil {
		return []SubtitleTrack{}, nil
	}
	return subtitleTracksFromRemoteDetail(encodedID, out), nil
}

// subtitleTracksFromRemoteDetail 把远程条目详情载荷里的外挂字幕轨转成
// SubtitleTrack 列表。抽成纯函数便于单测（不依赖网络与 repo）。
func subtitleTracksFromRemoteDetail(encodedID string, out map[string]any) []SubtitleTrack {
	sources := collectMediaSources(map[string]any{"MediaSources": out["MediaSources"]})
	if len(sources) == 0 {
		// 有的远程服务器只在顶层返回 MediaStreams（没有 MediaSources 数组）。
		sources = []map[string]any{{"MediaStreams": out["MediaStreams"]}}
	}
	tracks := make([]SubtitleTrack, 0, 4)
	for _, src := range sources {
		mediaSourceID, _ := src["Id"].(string)
		streams, _ := src["MediaStreams"].([]any)
		for _, s := range streams {
			stream, isMap := s.(map[string]any)
			if !isMap || stream["Type"] != "Subtitle" {
				continue
			}
			// 只列外挂字幕（与本地媒体的 DiscoverExternalOnly 口径一致）：
			// 容器内嵌字幕由播放器自己从文件里解，服务端不提取。
			if external, ok := stream["IsExternal"].(bool); ok && !external {
				continue
			}
			index := remoteItemInt(stream, "Index")
			if index <= 0 {
				continue
			}
			codec := strings.ToLower(strings.TrimSpace(remoteItemString(stream, "Codec")))
			lang := remoteItemString(stream, "Language")
			title := remoteItemString(stream, "DisplayTitle")
			if title == "" {
				title = lang
			}
			tracks = append(tracks, SubtitleTrack{
				Lang:   lang,
				Label:  title,
				Codec:  codec,
				Source: "external",
				// 与本地媒体同一套规则：ASS/SSA 交给网页播放器的 libass 渲染
				// （保留样式），其它文本格式由 /api/subtitles 转成 WebVTT。
				Delivery:    subtitleDeliveryForCodec(codec),
				StreamIndex: index,
				URL:         embyRemoteSubtitleURL(encodedID, mediaSourceID, strconv.Itoa(index), codec),
				// 网页播放器取字节走 /api/subtitles/:id?path=<Path>，远程条目
				// 没有本地文件，这里放一个可解析的引用（见 EncodeRemoteSubtitlePath），
				// handler 解出 mediaSourceId/index/codec 后回源远程取流。
				Path: EncodeRemoteSubtitlePath(mediaSourceID, index, codec),
			})
		}
	}
	return tracks
}

// RemotePlaybackInfo 拉取远程 PlaybackInfo，并按挂载的 proxy_play 配置重写
// 播放 URL：不代理=指向远程绝对地址（播放字节不过 MeBox）；代理=指向 MeBox
// 本地 /Videos/{encodedID} 端点（由 ProxyVideoStream 反代）。
func (r *EmbyRemoteService) RemotePlaybackInfo(ctx context.Context, mount *model.EmbyMount, acct *model.StrmAccount, remoteID, userID string) (map[string]any, error) {
	cfg, err := r.remoteConfigWithToken(ctx, acct)
	if err != nil {
		return nil, err
	}
	q := url.Values{"UserId": {r.remoteUserID(cfg)}}
	path := "/Items/" + url.PathEscape(remoteID) + "/PlaybackInfo"
	var out map[string]any
	if err := r.doGet(ctx, acct, cfg, path, q, &out); err != nil {
		return nil, err
	}
	RewriteEmbyRemoteIDs(out, mount.ID)
	r.rewritePlayURLs(out, mount, cfg, remoteID)
	return out, nil
}

// rewritePlayURLs 重写载荷内 MediaSources 的播放地址。
//
// 远程 Emby 的 PlaybackInfo 通常不返回 DirectStreamUrl（客户端靠它拼
// /Videos/{Id}/stream），因此这里总是强制构造播放地址。
//
// 地址一律是站内相对路径（/Videos/{encoded}/stream），不下发远程绝对 URL。
// Emby 客户端（Tsukimi、官方 App 的 ffmpeg 层等）把这个字段当作
// 「服务器基址 + /emby + 该字段」直接拼接，不看它是否已经带 scheme：给绝对
// 地址会拼出 /embyhttps://remote.example/... 这种不存在的路径，服务端 SPA
// 兜底返回 index.html，客户端拿到 HTML 后报「播放失败 · HTTP 404」。
// 直连/代理的分流改由 embyVideoStreamHandler 决定：proxy_play=false 时 302
// 到远程流端点，字节仍然不经过 MeBox，只是多一次跳转。
func (r *EmbyRemoteService) rewritePlayURLs(value any, mount *model.EmbyMount, cfg *EmbyRemoteConfig, remoteID string) {
	encoded := EncodeEmbyRemoteID(mount.ID, remoteID)
	sources := collectMediaSources(value)
	if sources == nil {
		return
	}
	for _, src := range sources {
		mediaSourceID, _ := src["Id"].(string)
		streamPath := "/Videos/" + url.PathEscape(encoded) + "/stream"
		// 带上 MediaSourceId 才能命中客户端选中的那个版本（同一集里可能同时
		// 存在 mkv 与空壳 mp4 两个源）。
		if mediaSourceID != "" {
			streamPath += "?MediaSourceId=" + url.QueryEscape(mediaSourceID)
		}
		src["DirectStreamUrl"] = streamPath
		if _, exists := src["TranscodingUrl"]; exists {
			src["TranscodingUrl"] = streamPath
		}
		rewriteSubtitleDeliveryURLs(src, encoded)
	}
}

// collectMediaSources 从载荷中取出所有 MediaSources（顶层或嵌套 Items 内）。
func collectMediaSources(value any) []map[string]any {
	var out []map[string]any
	switch typed := value.(type) {
	case map[string]any:
		if sources, ok := typed["MediaSources"].([]map[string]any); ok {
			out = append(out, sources...)
		} else if sources, ok := typed["MediaSources"].([]any); ok {
			for _, s := range sources {
				if m, isMap := s.(map[string]any); isMap {
					out = append(out, m)
				}
			}
		}
		if items, ok := typed["Items"]; ok {
			out = append(out, collectMediaSources(items)...)
		}
	case []any:
		for _, item := range typed {
			out = append(out, collectMediaSources(item)...)
		}
	case []map[string]any:
		for _, item := range typed {
			out = append(out, collectMediaSources(item)...)
		}
	}
	return out
}

var embySubtitleDeliveryRE = regexp.MustCompile(`/Subtitles/(\d+)/Stream(\.[A-Za-z0-9]+)?`)

// embyRemoteSubtitleURL 拼一条远程字幕在 MeBox 上的播放地址：
// /Videos/{encoded}/{mediaSourceId}/Subtitles/{index}/Stream.{ext}
func embyRemoteSubtitleURL(encodedID, mediaSourceID, index, codec string) string {
	delivery := "/Videos/" + url.PathEscape(encodedID)
	if msid := strings.TrimSpace(mediaSourceID); msid != "" {
		delivery += "/" + url.PathEscape(msid)
	}
	delivery += "/Subtitles/" + url.PathEscape(strings.TrimSpace(index)) + "/Stream"
	if ext := strings.TrimSpace(codec); ext != "" {
		delivery += "." + strings.TrimPrefix(strings.ToLower(ext), ".")
	}
	return delivery
}

// remoteSubtitlePathPrefix 标记「这条字幕轨在远程 Emby 上」。
//
// 网页播放器取字幕时会用列表里的 Path 原样拼
// /api/subtitles/:id?path=<Path>&token=...；远程条目的 Path 在远程机器上
// （/mnt/...），本地读不到。这里把远程定位信息编码进 Path，handler 认得
// 这个前缀就不去碰本地文件系统，直接回源远程 Emby。
const remoteSubtitlePathPrefix = "embyremote-sub:"

// EncodeRemoteSubtitlePath 把远程字幕的三要素编码成 Path 占位符。
func EncodeRemoteSubtitlePath(mediaSourceID string, index int, codec string) string {
	return remoteSubtitlePathPrefix + strings.Join([]string{
		strings.TrimSpace(mediaSourceID),
		strconv.Itoa(index),
		strings.TrimPrefix(strings.ToLower(strings.TrimSpace(codec)), "."),
	}, "|")
}

// DecodeRemoteSubtitlePath 解出 (mediaSourceID, index, codec)。不是远程
// 字幕占位符时返回 ok=false，调用方按本地文件路径处理。
func DecodeRemoteSubtitlePath(path string) (mediaSourceID, index, codec string, ok bool) {
	if !strings.HasPrefix(path, remoteSubtitlePathPrefix) {
		return "", "", "", false
	}
	parts := strings.SplitN(strings.TrimPrefix(path, remoteSubtitlePathPrefix), "|", 3)
	if len(parts) != 3 {
		return "", "", "", false
	}
	return parts[0], parts[1], parts[2], true
}

// rewriteSubtitleDeliveryURLs 把 MediaSource 内字幕轨道的 DeliveryUrl 改写到
// MeBox 自己的 Emby 兼容路由：
//
//	/Videos/{encoded}/{mediaSourceId}/Subtitles/{index}/Stream.{ext}
//
// 三段缺一不可：远程 Emby 只认带 MediaSourceId 且有扩展名的形式，少了任何
// 一段都直接 404（实测 /Videos/97388/Subtitles/2/Stream 与不带 .ass 的变体
// 全部 404）。index 与扩展名优先从远程原始 DeliveryUrl 里取，取不到就用
// MediaStream 自己的 Index 与 Codec。
//
// 远程 Emby 的 PlaybackInfo 通常根本不返回 DeliveryUrl（实测 bgp.yt 的
// PlaybackInfo / Items 载荷里都没有这个字段），所以不能像以前那样
// 「raw == "" 就跳过」——那样客户端拿到的字幕流没有任何可取地址，Yamby
// 这类完全依赖 DeliveryUrl 的客户端会判定「这集没有字幕」。
func rewriteSubtitleDeliveryURLs(src map[string]any, encodedID string) {
	if src == nil {
		return
	}
	streams, ok := src["MediaStreams"].([]any)
	if !ok {
		return
	}
	mediaSourceID, _ := src["Id"].(string)
	for _, s := range streams {
		stream, isMap := s.(map[string]any)
		if !isMap || stream["Type"] != "Subtitle" {
			continue
		}
		raw, _ := stream["DeliveryUrl"].(string)

		// 索引：远程 DeliveryUrl 里的数字优先，否则用流自身的 Index。
		idx := ""
		if m := embySubtitleDeliveryRE.FindStringSubmatch(raw); len(m) >= 2 {
			idx = m[1]
		}
		if idx == "" {
			if n := remoteItemInt(stream, "Index"); n > 0 {
				idx = strconv.Itoa(n)
			}
		}
		if idx == "" || idx == "0" {
			idx = "1"
		}

		// 扩展名：DeliveryUrl 的 .ext 优先，否则用 Codec（ass/srt/ssa/vtt）。
		ext := ""
		if m := embySubtitleDeliveryRE.FindStringSubmatch(raw); len(m) >= 3 {
			ext = strings.TrimPrefix(m[2], ".")
		}
		if ext == "" {
			ext = strings.TrimSpace(remoteItemString(stream, "Codec"))
		}

		stream["DeliveryUrl"] = embyRemoteSubtitleURL(encodedID, mediaSourceID, idx, ext)
		// Emby / Jellyfin 客户端判断「这条字幕能不能直接拉」看的是
		// DeliveryMethod=External + DeliveryUrl 的组合，缺一个就不列出来。
		if _, exists := stream["DeliveryMethod"]; !exists {
			stream["DeliveryMethod"] = "External"
		}
	}
}

// embyRemoteImageTagType 归一化图片类型：Emby 的 Art 与 Backdrop 指同一张图，
// 载荷里的 ImageTags 只会有 Primary / Backdrop 两个键。
func embyRemoteImageTagType(imageType string) string {
	switch strings.ToLower(strings.TrimSpace(imageType)) {
	case "primary", "poster":
		return "Primary"
	case "backdrop", "art", "background":
		return "Backdrop"
	default:
		return ""
	}
}

// remoteItemImageTag 从远程条目载荷读取某一类图片的原始 tag。载荷可能已被
// RewriteEmbyRemoteIDs 伪装过（tag 变成 embyremote~scope~tag），此处会还原。
func remoteItemImageTag(item map[string]any, imageType string) string {
	typ := embyRemoteImageTagType(imageType)
	if item == nil || typ == "" {
		return ""
	}
	var raw string
	switch tags := item["ImageTags"].(type) {
	case map[string]any:
		raw = anyString(tags[typ])
	case map[string]string:
		raw = tags[typ]
	}
	if raw == "" && typ == "Backdrop" {
		switch tags := item["BackdropImageTags"].(type) {
		case []any:
			if len(tags) > 0 {
				raw = anyString(tags[0])
			}
		case []string:
			if len(tags) > 0 {
				raw = tags[0]
			}
		}
	}
	if _, original, ok := DecodeEmbyRemoteID(raw); ok {
		return original
	}
	return strings.TrimSpace(raw)
}

// imageTagKey 是图片标签映射的键；不认识的图片类型返回空串（不记录）。
func imageTagKey(accountID, remoteID, imageType string) string {
	typ := embyRemoteImageTagType(imageType)
	if typ == "" || strings.TrimSpace(remoteID) == "" || strings.TrimSpace(accountID) == "" {
		return ""
	}
	return accountID + "|" + remoteID + "|" + typ
}

// rememberRemoteImageTagValue 记录单条图片标签（供 SeriesPrimaryImageTag 这类
// 散落在载荷其他字段里的标签使用）。
func (r *EmbyRemoteService) rememberRemoteImageTagValue(accountID, remoteID, imageType, tag string) {
	if r == nil || strings.TrimSpace(tag) == "" {
		return
	}
	if _, original, ok := DecodeEmbyRemoteID(tag); ok {
		tag = original
	}
	key := imageTagKey(accountID, remoteID, imageType)
	if key == "" {
		return
	}
	r.imageTagMu.Lock()
	defer r.imageTagMu.Unlock()
	if r.imageTags == nil || len(r.imageTags) > embyRemoteMaxImageTags {
		r.imageTags = make(map[string]string, 256)
	}
	r.imageTags[key] = tag
}

// rememberRemoteImageTags 记录载荷里出现的图片标签。载荷可以已被伪装。
func (r *EmbyRemoteService) rememberRemoteImageTags(accountID string, item map[string]any) {
	if r == nil || item == nil || strings.TrimSpace(accountID) == "" {
		return
	}
	remoteID := remoteItemString(item, "Id")
	if _, original, ok := DecodeEmbyRemoteID(remoteID); ok {
		remoteID = original
	}
	if strings.TrimSpace(remoteID) == "" {
		return
	}
	for _, imageType := range []string{"Primary", "Backdrop"} {
		if tag := remoteItemImageTag(item, imageType); tag != "" {
			r.rememberRemoteImageTagValue(accountID, remoteID, imageType, tag)
		}
	}
}

// remoteImageTag 查询已记录的图片标签；未知时返回空串（调用方退化为原行为）。
func (r *EmbyRemoteService) remoteImageTag(accountID, remoteID, imageType string) string {
	if r == nil {
		return ""
	}
	key := imageTagKey(accountID, remoteID, imageType)
	if key == "" {
		return ""
	}
	r.imageTagMu.RLock()
	defer r.imageTagMu.RUnlock()
	return r.imageTags[key]
}

// remoteImageTagQuery 返回追加到远程图片地址后的 tag 查询片段（含 & 前缀）。
// Emby 用 tag 作为图片 ETag/cache key：带上它之后，远端换图会改变 MeBox 的
// 磁盘缓存键，缩略图与客户端缓存都会随之失效，而不是永久停留在旧版本。
func (r *EmbyRemoteService) remoteImageTagQuery(accountID, remoteID, imageType string) string {
	tag := r.remoteImageTag(accountID, remoteID, imageType)
	if tag == "" {
		return ""
	}
	return "&tag=" + url.QueryEscape(tag)
}

// RemoteImageTagOfEncodedID 按伪装 ID 解析已记录的图片标签，供兼容层
// 回报 ImageTag（客户端据此决定是否复用自己缓存的图片）。
func (r *EmbyRemoteService) RemoteImageTagOfEncodedID(ctx context.Context, encodedID, imageType string) string {
	if r == nil {
		return ""
	}
	mountID, remoteID, ok := DecodeEmbyRemoteID(encodedID)
	if !ok {
		return ""
	}
	_, acct, _ := r.ResolveMount(ctx, mountID)
	if acct == nil {
		return ""
	}
	return r.remoteImageTag(acct.ID, remoteID, imageType)
}

// embyRemoteAccountID 空值安全的账号 ID 读取（构建图片 URL 时可能只有账号对象）。
func embyRemoteAccountID(acct *model.StrmAccount) string {
	if acct == nil {
		return ""
	}
	return acct.ID
}

// RemoteImageURL 构造远程图片绝对地址（由既有 ImageProxy 拉取透传）。
func (r *EmbyRemoteService) RemoteImageURL(ctx context.Context, acct *model.StrmAccount, remoteID, imageType string) (string, error) {
	cfg, err := r.configOf(acct)
	if err != nil {
		return "", err
	}
	return r.embyBase(cfg) + "/Items/" + url.PathEscape(remoteID) + "/Images/" + url.PathEscape(strings.ToLower(imageType)) +
		"?api_key=" + url.QueryEscape(cfg.Token) + r.remoteImageTagQuery(embyRemoteAccountID(acct), remoteID, imageType), nil
}

// rememberRemotePeople 记录远程人物名称到远程人物 ID 的映射，供旧式
// /Persons/{Name}/Images/{Type} 图片请求回源。客户端详情页通常先取条目详情，
// 此时 People 中的名称和 ID 已同时拿到，因此无需额外搜索远程人物。
func (r *EmbyRemoteService) rememberRemotePeople(mount *model.EmbyMount, payload map[string]any) {
	if r == nil || mount == nil || strings.TrimSpace(mount.AccountID) == "" || payload == nil {
		return
	}
	people := remotePeopleMaps(payload["People"])
	if len(people) == 0 {
		return
	}
	r.personMu.Lock()
	defer r.personMu.Unlock()
	if r.personImages == nil || len(r.personImages) > 20000 {
		r.personImages = make(map[string]embyRemotePersonImageRef, 256)
	}
	for _, person := range people {
		name := strings.TrimSpace(remoteItemString(person, "Name"))
		remoteID := strings.TrimSpace(remoteItemString(person, "Id"))
		if name == "" || remoteID == "" || IsEmbyRemoteID(remoteID) {
			continue
		}
		r.personImages[strings.ToLower(name)] = embyRemotePersonImageRef{
			accountID: mount.AccountID,
			remoteID:  remoteID,
		}
	}
}

// ResolveRemotePersonImageURL 按人物名称解析其远程头像地址。
func (r *EmbyRemoteService) ResolveRemotePersonImageURL(ctx context.Context, name, imageType string) (string, bool) {
	if r == nil {
		return "", false
	}
	key := strings.ToLower(strings.TrimSpace(name))
	if key == "" {
		return "", false
	}
	r.personMu.RLock()
	ref, ok := r.personImages[key]
	r.personMu.RUnlock()
	if !ok {
		return "", false
	}
	acct := r.AccountByID(ctx, ref.accountID)
	if acct == nil {
		return "", false
	}
	raw, err := r.RemoteImageURL(ctx, acct, ref.remoteID, imageType)
	if err != nil || strings.TrimSpace(raw) == "" {
		return "", false
	}
	return raw, true
}

func remotePeopleMaps(value any) []map[string]any {
	switch typed := value.(type) {
	case []map[string]any:
		return typed
	case []any:
		out := make([]map[string]any, 0, len(typed))
		for _, item := range typed {
			if person, ok := item.(map[string]any); ok {
				out = append(out, person)
			}
		}
		return out
	default:
		return nil
	}
}

// ─── 播放代理 ─────────────────────────────────────────────────────────────────

// ProxyVideoStream 反向代理远程 Emby 视频流（保留 Range 以支持拖动）。
func (r *EmbyRemoteService) ProxyVideoStream(ctx context.Context, w http.ResponseWriter, req *http.Request, acct *model.StrmAccount, remoteID string) error {
	cfg, err := r.configOf(acct)
	if err != nil {
		return err
	}
	var lastErr error
	for _, lineIdx := range r.lineOrder(cfg) {
		lineCfg := r.withLine(cfg, lineIdx)
		lineCfg.Token = cfg.Token
		lineCfg.RemoteUserID = cfg.RemoteUserID
		if strings.TrimSpace(lineCfg.Token) == "" {
			if err := r.ensureToken(ctx, acct, lineCfg); err != nil {
				lastErr = err
				if isEmbyLineFailoverError(err) {
					continue
				}
				return err
			}
			cfg.Token = lineCfg.Token
			cfg.RemoteUserID = lineCfg.RemoteUserID
		}
		err := r.proxyVideoStreamOnLine(ctx, w, req, lineCfg, remoteID)
		if err == nil {
			r.adoptWorkingLine(ctx, acct, cfg, lineIdx)
			return nil
		}
		lastErr = err
		if !isEmbyLineFailoverError(err) {
			return err
		}
	}
	if lastErr != nil {
		return lastErr
	}
	return errors.New("远程 Emby 视频流请求失败")
}

func (r *EmbyRemoteService) proxyVideoStreamOnLine(ctx context.Context, w http.ResponseWriter, req *http.Request, cfg *EmbyRemoteConfig, remoteID string) error {
	endpoint := r.embyBase(cfg) + "/Videos/" + url.PathEscape(remoteID) + "/stream"
	q := url.Values{}
	if mediaSourceID := strings.TrimSpace(req.URL.Query().Get("MediaSourceId")); mediaSourceID != "" {
		q.Set("MediaSourceId", mediaSourceID)
	}
	// 代理是纯 byte 中继：始终要求远程原文件直连（Static=true 阻止远程触发
	// ffmpeg 转码调度——远程转码可能未配置/故障，导致整个代理 500）。
	q.Set("Static", "true")
	q.Set("api_key", cfg.Token)
	if encoded := q.Encode(); encoded != "" {
		endpoint += "?" + encoded
	}
	upstream, err := http.NewRequestWithContext(ctx, http.MethodGet, endpoint, nil)
	if err != nil {
		return err
	}
	upstream.Header.Set("X-Emby-Token", cfg.Token)
	if rangeHeader := req.Header.Get("Range"); rangeHeader != "" {
		upstream.Header.Set("Range", rangeHeader)
	}
	resp, err := r.stream.Do(upstream)
	if err != nil {
		return fmt.Errorf("连接远程 Emby 视频流失败: %w", err)
	}
	defer resp.Body.Close()
	if resp.StatusCode >= 400 {
		data, _ := io.ReadAll(io.LimitReader(resp.Body, 256))
		detail := strings.TrimSpace(string(data))
		// 远程 Emby 对「整部剧/目录」这类自身没有媒体源的条目会直接 500，正文是
		// 一句 .NET 异常（如 Unable to cast object of type 'Series' to type
		// 'IHasMediaSources'）。原样丢给用户没人看得懂，也没有排查线索——细节进日志，
		// 给用户一句能照着做的提示。
		if r.log != nil {
			r.log.Warn("remote emby video stream rejected",
				zap.String("remote_id", remoteID),
				zap.Int("status", resp.StatusCode),
				zap.String("detail", detail),
			)
		}
		if resp.StatusCode >= 500 {
			return redactSensitiveError(fmt.Errorf("远程 Emby 无法播放该条目（HTTP %d）：请在详情页选择具体集数后重试", resp.StatusCode))
		}
		return redactSensitiveError(fmt.Errorf("远程 Emby 视频流失败(%d): %s", resp.StatusCode, detail))
	}
	for _, header := range []string{"Content-Type", "Content-Length", "Content-Range", "Accept-Ranges", "ETag", "Cache-Control"} {
		if value := resp.Header.Get(header); value != "" {
			w.Header().Set(header, value)
		}
	}
	if resp.StatusCode == http.StatusPartialContent || resp.StatusCode == http.StatusOK {
		w.WriteHeader(resp.StatusCode)
	} else {
		w.WriteHeader(resp.StatusCode)
	}
	if resp.StatusCode == http.StatusPartialContent || resp.StatusCode == http.StatusOK {
		_, _ = io.Copy(w, resp.Body)
	}
	return nil
}

// ProxySubtitle 反向代理远程 Emby 字幕流。
func (r *EmbyRemoteService) ProxySubtitle(ctx context.Context, w http.ResponseWriter, req *http.Request, acct *model.StrmAccount, remoteID, mediaSourceID, index, format string) error {
	cfg, err := r.configOf(acct)
	if err != nil {
		return err
	}
	var lastErr error
	for _, lineIdx := range r.lineOrder(cfg) {
		lineCfg := r.withLine(cfg, lineIdx)
		lineCfg.Token = cfg.Token
		lineCfg.RemoteUserID = cfg.RemoteUserID
		if strings.TrimSpace(lineCfg.Token) == "" {
			if err := r.ensureToken(ctx, acct, lineCfg); err != nil {
				lastErr = err
				if isEmbyLineFailoverError(err) {
					continue
				}
				return err
			}
			cfg.Token = lineCfg.Token
			cfg.RemoteUserID = lineCfg.RemoteUserID
		}
		err := r.proxySubtitleOnLine(ctx, w, lineCfg, remoteID, mediaSourceID, index, format)
		if err == nil {
			r.adoptWorkingLine(ctx, acct, cfg, lineIdx)
			return nil
		}
		lastErr = err
		if !isEmbyLineFailoverError(err) {
			return err
		}
	}
	if lastErr != nil {
		return lastErr
	}
	return errors.New("远程 Emby 字幕流请求失败")
}

// proxySubtitleOnLine 按远程 Emby 认的形式拼字幕地址：
// /Videos/{id}/{mediaSourceId}/Subtitles/{index}/Stream.{ext}
func (r *EmbyRemoteService) proxySubtitleOnLine(ctx context.Context, w http.ResponseWriter, cfg *EmbyRemoteConfig, remoteID, mediaSourceID, index, format string) error {
	endpoint := r.embyBase(cfg) + "/Videos/" + url.PathEscape(remoteID)
	if seg := strings.TrimSpace(mediaSourceID); seg != "" {
		endpoint += "/" + url.PathEscape(seg)
	}
	endpoint += "/Subtitles/" + url.PathEscape(index) + "/Stream"
	if ext := strings.TrimSpace(format); ext != "" {
		endpoint += "." + strings.TrimPrefix(ext, ".")
	}
	endpoint += "?api_key=" + url.QueryEscape(cfg.Token)
	upstream, err := http.NewRequestWithContext(ctx, http.MethodGet, endpoint, nil)
	if err != nil {
		return err
	}
	upstream.Header.Set("X-Emby-Token", cfg.Token)
	resp, err := r.stream.Do(upstream)
	if err != nil {
		return fmt.Errorf("连接远程 Emby 字幕流失败: %w", err)
	}
	defer resp.Body.Close()
	if resp.StatusCode >= 400 {
		return fmt.Errorf("远程 Emby 字幕流失败(%d)", resp.StatusCode)
	}
	if value := resp.Header.Get("Content-Type"); value != "" {
		w.Header().Set("Content-Type", value)
	}
	w.WriteHeader(resp.StatusCode)
	if resp.StatusCode == http.StatusOK {
		_, _ = io.Copy(w, resp.Body)
	}
	return nil
}

// ─── 播放状态透传 ──────────────────────────────────────────────────────────────

// ProxySetPlayed 把「已看/未看」状态透传到远程 Emby（MeBox 本地不落库）。
func (r *EmbyRemoteService) ProxySetPlayed(ctx context.Context, acct *model.StrmAccount, remoteID string, played bool) error {
	cfg, err := r.configOf(acct)
	if err != nil {
		return err
	}
	if err := r.ensureToken(ctx, acct, cfg); err != nil {
		return err
	}
	method := http.MethodPost
	path := "/Users/" + url.PathEscape(r.remoteUserID(cfg)) + "/PlayedItems/" + url.PathEscape(remoteID)
	if !played {
		method = http.MethodDelete
	}
	return r.doMutate(ctx, acct, cfg, method, path)
}

// ProxySetFavorite 把「收藏/取消收藏」状态透传到远程 Emby。
func (r *EmbyRemoteService) ProxySetFavorite(ctx context.Context, acct *model.StrmAccount, remoteID string, favorite bool) error {
	cfg, err := r.configOf(acct)
	if err != nil {
		return err
	}
	if err := r.ensureToken(ctx, acct, cfg); err != nil {
		return err
	}
	method := http.MethodPost
	path := "/Users/" + url.PathEscape(r.remoteUserID(cfg)) + "/FavoriteItems/" + url.PathEscape(remoteID)
	if !favorite {
		method = http.MethodDelete
	}
	return r.doMutate(ctx, acct, cfg, method, path)
}

func (r *EmbyRemoteService) doMutate(ctx context.Context, acct *model.StrmAccount, cfg *EmbyRemoteConfig, method, path string) error {
	var lastErr error
	for _, lineIdx := range r.lineOrder(cfg) {
		lineCfg := r.withLine(cfg, lineIdx)
		lineCfg.Token = cfg.Token
		lineCfg.RemoteUserID = cfg.RemoteUserID
		if strings.TrimSpace(lineCfg.Token) == "" {
			if err := r.ensureToken(ctx, acct, lineCfg); err != nil {
				lastErr = err
				if isEmbyLineFailoverError(err) {
					continue
				}
				return err
			}
			cfg.Token = lineCfg.Token
			cfg.RemoteUserID = lineCfg.RemoteUserID
		}
		err := r.doMutateOnLine(ctx, lineCfg, method, path)
		if err == nil {
			r.adoptWorkingLine(ctx, acct, cfg, lineIdx)
			return nil
		}
		lastErr = err
		if !isEmbyLineFailoverError(err) {
			return err
		}
	}
	if lastErr != nil {
		return lastErr
	}
	return errors.New("远程 Emby 状态同步失败")
}

func (r *EmbyRemoteService) doMutateOnLine(ctx context.Context, cfg *EmbyRemoteConfig, method, path string) error {
	endpoint := r.embyBase(cfg) + path + "?api_key=" + url.QueryEscape(cfg.Token)
	req, err := http.NewRequestWithContext(ctx, method, endpoint, nil)
	if err != nil {
		return err
	}
	req.Header.Set("X-Emby-Token", cfg.Token)
	// 状态同步同样走远程并发闸门：它和首页那批 Latest 请求共用对方服务器。
	release, err := r.enterRemoteGate(ctx)
	if err != nil {
		return err
	}
	defer release()
	resp, err := r.http.Do(req)
	if err != nil {
		return redactSensitiveError(fmt.Errorf("请求远程 Emby 失败: %w", err))
	}
	defer resp.Body.Close()
	if resp.StatusCode >= 300 {
		data, _ := io.ReadAll(io.LimitReader(resp.Body, 256))
		return redactSensitiveError(fmt.Errorf("远程 Emby 状态同步失败(%d): %s", resp.StatusCode, strings.TrimSpace(string(data))))
	}
	return nil
}
