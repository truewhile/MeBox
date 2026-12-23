package service

import (
	"context"
	"strings"
	"sync"
	"time"

	"github.com/truewhile/MeBox/internal/repository"
)

// cloudPlaybackCacheTTL 是云盘播放设置的缓存时长。
//
// 这几个设置只由管理员在设置页改动，一次翻页内不可能变；而每张云盘卡都会
// 询问一次（4 次 setting.Get），全 .strm 的库一次翻 200 张卡就是 800 次查询。
// 缓存 3 秒既不影响「改完立即生效」（最多晚 3 秒），也足以覆盖任意一次翻页。
const cloudPlaybackCacheTTL = 3 * time.Second

// cloudPlaybackCacheMaxRepos 是缓存条目上限（每条对应一个 repository 实例）。
const cloudPlaybackCacheMaxRepos = 32

type cloudPlaybackCacheEntry struct {
	opts CloudPlaybackOptions
	at   time.Time
}

// cloudPlaybackCache 按 repository 实例分别缓存。
//
// 不能做成进程级单例：同一进程里可能同时存在多个 Container（测试里每个用例
// 一个新库），单例会把这些库的设置互相串味，表现为用例顺序依赖、-shuffle 就翻。
var cloudPlaybackCache = struct {
	mu     sync.Mutex
	byRepo map[*repository.Container]cloudPlaybackCacheEntry
}{byRepo: make(map[*repository.Container]cloudPlaybackCacheEntry)}

func cachedCloudPlaybackSettings(repo *repository.Container) (CloudPlaybackOptions, bool) {
	if repo == nil {
		return CloudPlaybackOptions{}, false
	}
	cloudPlaybackCache.mu.Lock()
	defer cloudPlaybackCache.mu.Unlock()
	entry, ok := cloudPlaybackCache.byRepo[repo]
	if !ok || time.Since(entry.at) > cloudPlaybackCacheTTL {
		if ok {
			delete(cloudPlaybackCache.byRepo, repo)
		}
		return CloudPlaybackOptions{}, false
	}
	return entry.opts, true
}

func rememberCloudPlaybackSettings(repo *repository.Container, opts CloudPlaybackOptions) {
	if repo == nil {
		return
	}
	cloudPlaybackCache.mu.Lock()
	defer cloudPlaybackCache.mu.Unlock()
	if len(cloudPlaybackCache.byRepo) >= cloudPlaybackCacheMaxRepos {
		cloudPlaybackCache.byRepo = make(map[*repository.Container]cloudPlaybackCacheEntry)
	}
	cloudPlaybackCache.byRepo[repo] = cloudPlaybackCacheEntry{opts: opts, at: time.Now()}
}

// invalidateCloudPlaybackSettingsCache 丢弃全部缓存。设置被写入/删除时由
// repository 的设置变更钩子触发，保证设置页改完立刻生效。
func invalidateCloudPlaybackSettingsCache() {
	cloudPlaybackCache.mu.Lock()
	defer cloudPlaybackCache.mu.Unlock()
	cloudPlaybackCache.byRepo = make(map[*repository.Container]cloudPlaybackCacheEntry)
}

// ResetCloudPlaybackSettingsCacheForTest 供测试显式清空，避免用例之间顺序依赖。
func ResetCloudPlaybackSettingsCacheForTest() { invalidateCloudPlaybackSettingsCache() }

func init() {
	// 任何设置写入都可能影响云盘播放选项，整体失效（一次 map 重建，代价可忽略）。
	repository.RegisterOnSettingChanged(func(string) { invalidateCloudPlaybackSettingsCache() })
}

// CloudPlaybackSettings 返回云盘播放选项，带 3 秒缓存（见 cloudPlaybackCacheTTL）。
func CloudPlaybackSettings(ctx context.Context, repo *repository.Container) CloudPlaybackOptions {
	if opts, ok := cachedCloudPlaybackSettings(repo); ok {
		return opts
	}
	opts, readable := loadCloudPlaybackSettings(ctx, repo)
	// 读失败不缓存：否则一次 SQLITE_BUSY 会把「两条路都关」的默认值钉住 3 秒，
	// 云盘播放行为随机翻转，而日志里只有一条 Get 报错，看不出因果。
	if readable {
		rememberCloudPlaybackSettings(repo, opts)
	}
	return opts
}

func loadCloudPlaybackSettings(ctx context.Context, repo *repository.Container) (CloudPlaybackOptions, bool) {
	opts := CloudPlaybackOptions{
		STRMEnabled:          false,
		RedirectProxyEnabled: true,
		PreferredMode:        CloudPlaybackModeRedirectProxy,
	}
	if repo == nil || repo.Setting == nil {
		return opts, false
	}
	// 先确认这几个键都读得动：任何一次读失败都放弃本次缓存，交给下次重试。
	for _, key := range []string{
		CloudPlaybackModeSettingKey,
		STRMEnabledSettingKey,
		CloudPlaybackSTRMEnabledSettingKey,
		CloudPlaybackRedirectEnabledSettingKey,
	} {
		if _, err := repo.Setting.Get(ctx, key); err != nil {
			return opts, false
		}
	}
	modeRaw, hasMode := settingValue(ctx, repo, CloudPlaybackModeSettingKey)
	if mode := normalizeCloudPlaybackMode(modeRaw); mode != "" {
		opts.PreferredMode = mode
	}
	legacySTRM, hasLegacySTRM := settingValue(ctx, repo, STRMEnabledSettingKey)
	legacySTRMEnabled := hasLegacySTRM && parseBoolSetting(legacySTRM, false)
	if !hasMode && legacySTRMEnabled {
		opts.PreferredMode = CloudPlaybackModeSTRM
	}
	if raw, ok := settingValue(ctx, repo, CloudPlaybackSTRMEnabledSettingKey); ok {
		opts.STRMEnabled = parseBoolSetting(raw, false)
	} else if hasLegacySTRM {
		opts.STRMEnabled = legacySTRMEnabled
	} else if hasMode && opts.PreferredMode == CloudPlaybackModeSTRM {
		opts.STRMEnabled = true
	}
	if raw, ok := settingValue(ctx, repo, CloudPlaybackRedirectEnabledSettingKey); ok {
		opts.RedirectProxyEnabled = parseBoolSetting(raw, true)
	} else if hasMode && opts.PreferredMode == CloudPlaybackModeRedirectProxy {
		opts.RedirectProxyEnabled = true
	}
	if opts.PreferredMode == CloudPlaybackModeSTRM && !opts.STRMEnabled && opts.RedirectProxyEnabled {
		opts.PreferredMode = CloudPlaybackModeRedirectProxy
	}
	if opts.PreferredMode == CloudPlaybackModeRedirectProxy && !opts.RedirectProxyEnabled && opts.STRMEnabled {
		opts.PreferredMode = CloudPlaybackModeSTRM
	}
	return opts, true
}

func CloudPlaybackMode(ctx context.Context, repo *repository.Container) string {
	opts := CloudPlaybackSettings(ctx, repo)
	switch opts.PreferredMode {
	case CloudPlaybackModeSTRM:
		if opts.STRMEnabled {
			return CloudPlaybackModeSTRM
		}
		if opts.RedirectProxyEnabled {
			return CloudPlaybackModeRedirectProxy
		}
	case CloudPlaybackModeRedirectProxy:
		if opts.RedirectProxyEnabled {
			return CloudPlaybackModeRedirectProxy
		}
		if opts.STRMEnabled {
			return CloudPlaybackModeSTRM
		}
	}
	return ""
}

func STRMPlaybackEnabled(ctx context.Context, repo *repository.Container) bool {
	return CloudPlaybackSettings(ctx, repo).STRMEnabled
}

func cloudPlaybackModeEnabled(ctx context.Context, repo *repository.Container, mode string) bool {
	opts := CloudPlaybackSettings(ctx, repo)
	switch normalizeCloudPlaybackMode(mode) {
	case CloudPlaybackModeSTRM:
		return opts.STRMEnabled
	case CloudPlaybackModeRedirectProxy:
		return opts.RedirectProxyEnabled
	default:
		return opts.STRMEnabled || opts.RedirectProxyEnabled
	}
}

func settingValue(ctx context.Context, repo *repository.Container, key string) (string, bool) {
	if repo == nil || repo.Setting == nil {
		return "", false
	}
	v, err := repo.Setting.Get(ctx, key)
	if err != nil || strings.TrimSpace(v) == "" {
		return "", false
	}
	return v, true
}

func normalizeCloudPlaybackMode(raw string) string {
	switch strings.ToLower(strings.TrimSpace(raw)) {
	case "strm", "strmurl", "strm_url", "api_stream", "api-stream":
		return CloudPlaybackModeSTRM
	case "302", "proxy", "reverse_proxy", "redirect", "redirect_proxy", "302_proxy", "302-proxy", "cloud":
		return CloudPlaybackModeRedirectProxy
	default:
		return ""
	}
}
