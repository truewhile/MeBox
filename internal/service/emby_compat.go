// Package service — Emby/Jellyfin compatibility shim.
//
// EmbyService produces JSON envelopes shaped like the most-consumed
// Emby-API endpoints so existing players (Infuse / Yamby / Hills /
// Senplayer / Kodi NextPVR extension / iOS native clients) can talk to
// MeBox without a custom plugin.
//
// The shim is read-mostly: items, images, playback are fully covered;
// 播放进度上报 / 收藏切换 是写路径但走我们自己的 PlaybackHistory /
// Favorite 表，所以 Emby 客户端的"标记已看 / 收藏"也会反向同步到
// 我们自己的 React UI。
package service

import (
	"context"
	"regexp"
	"sync"
	"time"

	"github.com/truewhile/MeBox/internal/config"
	"github.com/truewhile/MeBox/internal/model"
	"github.com/truewhile/MeBox/internal/repository"
	"go.uber.org/zap"
	"golang.org/x/sync/singleflight"
)

// 用一个固定的 ServerId 字符串。Emby 客户端会缓存这个 id，第一次见到
// 该 id 后会把所有派生数据（cookie/收藏/历史）和它绑定。
const embyServerID = "mebox-001"

// embyCompatVersion deliberately reports an Emby 4.x server. Official Emby
// clients reject Jellyfin-style 10.x identities as unsupported/too old during
// the login handshake, even when the API shape is compatible enough for us.
const embyCompatVersion = "4.8.10.0"

const (
	embyLocalAuthenticationProviderID = "Emby.Server.Implementations.LocalAuthenticationProvider" // #nosec G101 -- Emby provider identifier, not a credential.
	embyLocalPasswordResetProviderID  = "Emby.Server.Implementations.LocalPasswordResetProvider"  // #nosec G101 -- Emby provider identifier, not a credential.
)

// PlaybackDirectOnlySettingKey 控制「客户端直连解码」模式：开启后宿主机
// 不再提供转码，所有播放交给第三方客户端本地解码（direct play / 302 直链），
// 以释放宿主机 CPU 资源。
const PlaybackDirectOnlySettingKey = "playback.direct_only"

// EmbyService produces Emby-shaped JSON.
type EmbyService struct {
	cfg      *config.Config
	log      *zap.Logger
	repo     *repository.Container
	cache    *RuntimeCacheService
	subtitle *SubtitleService
	remote   *EmbyRemoteService // 远程 Emby 联邦聚合（可为 nil：未启用）

	virtualMu      sync.RWMutex
	virtualSeries  map[string]embySeriesCacheEntry
	virtualSeasons map[string]embySeasonCacheEntry
	virtualArtwork map[string]embyArtworkCacheEntry
	// virtualGroups 把「整库虚拟剧集分组」的扫描折叠成一次。
	//
	// 客户端刷新首页时会同时请求 73 个库的 Latest，每个库的卡片和海报都要
	// 各自的虚拟 series 分组。不同剧的分组缓存键不同，singleflight 键也不同，
	// 于是第一波请求会并发重扫整张 media 表（生产环境实测冷启动 14-17s）。
	// 按用户折叠成一次扫描后，同一波请求共享结果并整批进缓存。
	virtualGroups singleflight.Group
	// virtualScanAt 记录每个用户最近一次整库扫描的时间，用于避免为同一个
	// 不存在的 id 反复重扫（必须按用户区分：可见性不同，别人的快照不能当
	// 自己的答案）。由 virtualMu 保护。
	virtualScanAt map[string]time.Time

	visibilityMu    sync.RWMutex
	visibilityCache map[string]embyVisibilityCacheEntry

	libraryCoverMu    sync.Mutex
	libraryCoverCache map[string]embyArtworkCacheEntry

	peopleMu    sync.RWMutex
	peopleCache map[string]embyPeopleCacheEntry

	// latestFlight collapses the homepage stampede: clients request Latest
	// for every library at once, and a shared expiry used to rebuild each
	// library in parallel.
	latestFlight  singleflight.Group
	latestRefresh sync.Map

	// collapseIndexFlight 合并「折叠顺序表」的首次构建：缓存过期时多个
	// 客户端同时翻页，只让第一个去扫全库，其余等同一份结果。
	collapseIndexFlight singleflight.Group

	tmdb          *TMDbProvider
	adult         *AdultProvider
	personImageMu sync.RWMutex
	personImages  map[string]string

	// personQuery 读 persons / media_people 两张表（可为 nil：未注入时退回
	// TMDb / NFO 的实时解析）。
	personQuery *PersonQueryService

	// discovery 提供 NextUp / Similar / Genres 的候选集。它只选候选，
	// DTO 形状仍由本服务统一产出，避免同一部剧在不同接口上长得不一样。
	discovery *MediaDiscoveryService
}

// NewEmbyService is the constructor.
func NewEmbyService(cfg *config.Config, log *zap.Logger, repo *repository.Container) *EmbyService {
	return &EmbyService{cfg: cfg, log: log, repo: repo}
}

// SetEmbyRemote 注入远程 Emby 联邦聚合服务（nil 表示未启用）。
func (e *EmbyService) SetEmbyRemote(remote *EmbyRemoteService) *EmbyService {
	if e != nil {
		e.remote = remote
	}
	return e
}

// SetDiscovery 注入发现类查询服务（NextUp / Similar / Genres）。
func (e *EmbyService) SetDiscovery(discovery *MediaDiscoveryService) *EmbyService {
	if e != nil {
		e.discovery = discovery
	}
	return e
}

// discoveryService 返回发现服务；未注入时按需构造，保证 Emby 接口在任何
// 组装顺序下都不会因为缺少注入而返回空结果。
func (e *EmbyService) discoveryService() *MediaDiscoveryService {
	if e == nil {
		return nil
	}
	if e.discovery == nil {
		e.discovery = NewMediaDiscoveryService(e.log, e.repo)
	}
	return e.discovery
}

// SetTMDbProvider wires the TMDb client used for detail-time cast/crew lookup.
func (e *EmbyService) SetTMDbProvider(tmdb *TMDbProvider) *EmbyService {
	if e != nil {
		e.tmdb = tmdb
	}
	return e
}

// SetAdultProvider wires the on-demand adult-metadata provider used when a
// detail request needs cast/crew not stored in the database.
func (e *EmbyService) SetAdultProvider(adult *AdultProvider) *EmbyService {
	if e != nil {
		e.adult = adult
	}
	return e
}

func (e *EmbyService) SetRuntimeCache(cache *RuntimeCacheService) *EmbyService {
	if e != nil {
		e.cache = cache
	}
	return e
}

// SetSubtitleService wires the external-subtitle discovery service into the
// Emby shim so MediaStreams can advertise sideloaded subtitle tracks. It is
// nil-safe: when subtitle is nil, mediaStreams simply emits no subtitle
// streams and keeps the pre-existing Video/Audio behaviour.
func (e *EmbyService) SetSubtitleService(subtitle *SubtitleService) *EmbyService {
	if e != nil {
		e.subtitle = subtitle
	}
	return e
}

// ─── Items ───────────────────────────────────────────────────────────────────

// ItemsParams 是 /Items 与 /Users/{uid}/Items 共用的查询参数。
type ItemsParams struct {
	UserID           string
	ParentID         string
	IDs              []string
	SearchTerm       string
	IncludeItemTypes []string
	Filters          []string
	Recursive        bool
	SortBy           string
	SortOrder        string
	Limit            int
	StartIndex       int
	// Fields 是客户端声明「这次要哪些重字段」（逗号分隔）。列表接口默认只返回
	// 轻量字段；MediaSources 这类要反查同组行的重字段只在客户端点名时才生成。
	Fields []string
	// SeasonIndex 对应客户端的 Season / SeasonIndex 查询参数（季序号，0 为特别篇）。
	// nil 表示不按季过滤；非 nil 时只返回该季的剧集。客户端普遍用季序号而不是
	// 虚拟季 ID 请求剧集，缺了它 /Shows/{id}/Episodes?Season=N 会返回整部剧。
	SeasonIndex *int
}

const (
	embyVirtualSeriesPrefix = "msgo-series-"
	embyVirtualSeasonPrefix = "msgo-season-"
	embyVirtualCacheTTL     = 10 * time.Minute
	embyPeopleCacheTTL      = 6 * time.Hour
	embyPeopleEmptyCacheTTL = 15 * time.Minute
	embyVisibilityCacheTTL  = 30 * time.Second
	embySeriesGroupingLimit = maxMediaSearchLimit
	// Virtual artwork used to be wiped entirely once the in-memory map crossed
	// a few thousand entries. A homepage refresh asks Latest for every library
	// at once, so that wipe dropped the series the client was about to paint.
	// Caps are sized for that fan-out; overflow evicts the oldest entries only.
	embyVirtualSeriesCap  = 8000
	embyVirtualSeasonCap  = 16000
	embyVirtualArtworkCap = 24000
	// embySeriesGroupBulkCacheEpisodes 限制一次批量记忆的剧集行数。
	//
	// 批量记忆把「一次扫描服务整页卡片 + 整页海报」的收益拿满，但同时让整库
	// 剧集常驻内存。超过该量级时退回只缓存命中的那一部，避免大库吃光内存。
	embySeriesGroupBulkCacheEpisodes = 8000
	// embyVirtualScanGrace 是「刚做过整库虚拟剧集扫描」的保护窗口。窗口内再
	// 请求一个不在缓存里的虚拟 series ID，直接按不存在处理，避免为同一个
	// 未知 id 反复重扫整库。
	embyVirtualScanGrace = 10 * time.Second
	// Clients that already cached the 1x1 placeholder treat a stable tag as
	// immutable. Virtual ids are the ones that served that placeholder, so
	// only those tags get a suffix that forces a refetch.
	embyVirtualPrimaryTagSuffix  = "-p2"
	embyVirtualBackdropTagSuffix = "-bd2"
)

var (
	embySeasonDirRE    = regexp.MustCompile(`(?i)^(season[\s._-]*\d+|s\d+|specials?|sp|ovas?|oads?|ovds?|onas?|extras?|bonus(?:es)?|omake|picture[\s._-]*drama|ncop|nced|第\s*[0-9一二三四五六七八九十百零两]+\s*季|特别篇|特別篇|番外|特典|画像特典)$`)
	embySeasonSuffixRE = regexp.MustCompile(`(?i)(?:[\s._-]+(?:season[\s._-]*\d+|s\d+|第\s*[0-9一二三四五六七八九十百零两]+\s*季|specials?|sp|ovas?|oads?|ovds?|onas?|extras?|bonus(?:es)?|omake|picture[\s._-]*drama|ncop|nced|特别篇|特別篇|番外|特典|画像特典)|\s*第\s*[0-9一二三四五六七八九十百零两]+\s*季)\s*$`)
	embyYearSuffixRE   = regexp.MustCompile(`\s*[\(（\[]\d{4}[\)）\]]\s*$`)
	embyEpisodeTitleRE = regexp.MustCompile(`(?i)\s*[-_ ]*s\d{1,2}e\d{1,3}.*$`)
)

type embyVisibilityCacheEntry struct {
	visibility MediaVisibility
	expiresAt  time.Time
}

// embyPeopleCacheEntry avoids re-statting/decoding the same NFO for every
// list refresh. TV clients commonly request the same posters/items repeatedly.
type embyPeopleCacheEntry struct {
	people    []map[string]any
	expiresAt time.Time
}

// Items paginates media in Emby's hierarchy. Episodic libraries are exposed as
// Series -> Season -> Episode so Infuse/Vidhub/SenPlayer stop treating every
// episode as a separate movie card. 带 embyremote~ 前缀的 ParentID / 搜索自动
// 路由到远程 Emby（联邦聚合，远程数据不落库）。
func (e *EmbyService) Items(ctx context.Context, p ItemsParams) (map[string]any, error) {
	if p.Limit <= 0 || p.Limit > 500 {
		p.Limit = 50
	}
	if p.StartIndex < 0 {
		p.StartIndex = 0
	}
	if len(p.IncludeItemTypes) > 0 && !containsSupportedEmbyItemType(p.IncludeItemTypes) {
		return emptyItemsEnvelope(p.StartIndex), nil
	}

	if e.remote != nil {
		// 远程目录浏览：ParentId 带远程前缀 → 完整转发给远程 Emby 承接分页。
		if IsEmbyRemoteID(p.ParentID) {
			if containsEmbyFilter(p.Filters, "IsFavorite") {
				return e.favoriteItems(ctx, p)
			}
			// 继续观看必须走 MeBox 本地 PlaybackHistory，不能转发到远程共用账号。
			if containsEmbyFilter(p.Filters, "IsResumable") {
				return e.resumableItems(ctx, p)
			}
			mountID, _, _ := DecodeEmbyRemoteID(p.ParentID)
			mount, acct, _ := e.remote.ResolveMount(ctx, mountID)
			if mount == nil || acct == nil {
				return emptyItemsEnvelope(p.StartIndex), nil
			}
			if !EmbyMountLibraryAllowed(e.mediaVisibility(ctx, p.UserID), mount) {
				return emptyItemsEnvelope(p.StartIndex), nil
			}
			out, err := e.remote.RemoteItems(ctx, mount, acct, p)
			if err != nil {
				return nil, err
			}
			if err := e.mergeRemoteUserData(ctx, p.UserID, out); err != nil {
				return nil, err
			}
			return out, nil
		}
		// 全局搜索：无 ParentId 且带搜索词 → 聚合本地 + 全部远程。
		if p.ParentID == "" && p.SearchTerm != "" {
			return e.aggregatedSearch(ctx, p)
		}
	}

	if containsEmbyFilter(p.Filters, "IsResumable") {
		return e.resumableItems(ctx, p)
	}
	if containsEmbyFilter(p.Filters, "IsFavorite") {
		return e.favoriteItems(ctx, p)
	}

	if len(p.IDs) > 0 {
		items := make([]map[string]any, 0, len(p.IDs))
		for _, id := range p.IDs {
			item, err := e.Item(ctx, id, p.UserID)
			if err != nil {
				return nil, err
			}
			if item != nil {
				items = append(items, item)
			}
		}
		return map[string]any{"Items": items, "TotalRecordCount": len(items), "StartIndex": 0}, nil
	}

	if containsOnlyFolderItemTypes(p.IncludeItemTypes) {
		if p.ParentID == "" {
			return e.Views(ctx, p.UserID)
		}
		if episodic, err := e.libraryIsEpisodic(ctx, p.ParentID); err != nil {
			return nil, err
		} else if episodic {
			return e.seriesItemsForLibrary(ctx, p.ParentID, p)
		}
		return map[string]any{"Items": []map[string]any{}, "TotalRecordCount": 0, "StartIndex": p.StartIndex}, nil
	}

	if p.ParentID == "" && p.SearchTerm == "" && !p.Recursive && len(p.IncludeItemTypes) == 0 && len(p.Filters) == 0 {
		return e.Views(ctx, p.UserID)
	}

	if season, ok, err := e.findSeasonGroup(ctx, p.ParentID, p.UserID); err != nil {
		return nil, err
	} else if ok {
		return e.episodeItems(ctx, season.Episodes, p)
	}

	if series, ok, err := e.findSeriesGroup(ctx, p.ParentID, p.UserID); err != nil {
		return nil, err
	} else if ok {
		if p.Recursive || containsItemType(p.IncludeItemTypes, "Episode") {
			return e.episodeItems(ctx, series.Episodes, p)
		}
		seasons := e.seasonsForSeries(series)
		items := make([]map[string]any, 0, len(seasons))
		for _, season := range pageSlice(seasons, p.StartIndex, p.Limit) {
			items = append(items, e.seasonPayload(season))
		}
		return map[string]any{"Items": items, "TotalRecordCount": len(seasons), "StartIndex": p.StartIndex}, nil
	}

	if p.ParentID != "" {
		if episodic, err := e.libraryIsEpisodic(ctx, p.ParentID); err != nil {
			return nil, err
		} else if episodic && !p.Recursive && !containsItemType(p.IncludeItemTypes, "Episode") {
			return e.seriesItemsForLibrary(ctx, p.ParentID, p)
		}
	}

	// 客户端刷新首页时常用 Movie,Series,Video 这种混合类型一次取「最新」行。
	// 只有剧集库才该折叠成剧集卡片：seriesItemsForLibrary 只查
	// (season_num>0 OR episode_num>0)，电影库走到这里会让整行返回 0 条。
	if containsItemType(p.IncludeItemTypes, "Series") && !containsItemType(p.IncludeItemTypes, "Episode") {
		episodic := true
		if p.ParentID != "" {
			if value, err := e.libraryIsEpisodic(ctx, p.ParentID); err == nil {
				episodic = value
			}
		}
		if episodic {
			return e.seriesItemsForLibrary(ctx, p.ParentID, p)
		}
		// 非剧集库：只请求 Series 时确实没有可返回的条目；混合类型则落回
		// mediaItems，由它按 Movie 过滤，而不是整行判空。
		if !containsItemType(p.IncludeItemTypes, "Movie") && !containsItemType(p.IncludeItemTypes, "Video") {
			return emptyItemsEnvelope(p.StartIndex), nil
		}
	}

	// 电影库的「常规浏览」(未指定 IncludeItemTypes): 电影库里偶尔混入按
	// Season/SxxE 结构整理的内容(如整合成剧集的剧场版 / 合集动画)。这些行若按
	// 散装单集(Episode)漏出,在 Infuse/yamby 等客户端表现为「整部剧被拆成一堆
	// 单集卡片」。方案 B: 把它们按整剧聚成 Series 卡片,与真正的电影(Movie)并列
	// 展示在同一电影库视图。仅在该电影库确实含此类内容时才走此分支,普通电影库
	// 仍走 mediaItems(保留其缓存 / 版本合并逻辑)。
	if p.ParentID != "" && !p.Recursive && len(p.IncludeItemTypes) == 0 {
		if episodic, err := e.libraryIsEpisodic(ctx, p.ParentID); err == nil && !episodic {
			if has, err := e.movieLibraryHasEpisodicContent(ctx, p.ParentID); err == nil && has {
				return e.movieLibraryItems(ctx, p)
			}
		}
	}
	return e.mediaItems(ctx, p)
}

// aggregatedSearch 把本地媒体库与全部启用的远程 Emby 的搜索结果合并为一个
// 分页载荷。本地结果保持原有分页语义，远程各自取一页（Limit 同款）后按
// SortBy 做稳定排序切片。
func (e *EmbyService) aggregatedSearch(ctx context.Context, p ItemsParams) (map[string]any, error) {
	local, err := e.mediaItems(ctx, p)
	if err != nil {
		return nil, err
	}
	type remoteReply struct {
		acct     *model.StrmAccount
		envelope map[string]any
	}
	mounts, aerr := e.remote.ListMounts(ctx)
	replies := make([]*remoteReply, 0, len(mounts))
	if aerr == nil {
		type mountSearchJob struct {
			idx   int
			mount *model.EmbyMount
			acct  *model.StrmAccount
		}
		jobs := make([]*mountSearchJob, 0, len(mounts))
		for i := range mounts {
			m := mounts[i]
			if !m.Enabled {
				continue
			}
			if !EmbyMountLibraryAllowed(e.mediaVisibility(ctx, p.UserID), &m) {
				continue
			}
			acct := e.remote.AccountByID(ctx, m.AccountID)
			if acct == nil {
				continue
			}
			// idx 使用 jobs 内的序号（而非 mounts 下标）：fetched 按
			// len(jobs) 分配，必须与 jobs 下标对齐，否则越界 panic。
			jobs = append(jobs, &mountSearchJob{idx: len(jobs), mount: &mounts[i], acct: acct})
		}
		// 并发搜索各挂载（限并发 + 单挂载超时）：串行时每挂载最多
		// 15s×线路数，多挂载下首屏延迟被成倍放大。结果按挂载顺序合并。
		sem := make(chan struct{}, 4)
		var wg sync.WaitGroup
		fetched := make([]*remoteReply, len(jobs))
		for _, job := range jobs {
			wg.Add(1)
			go func(job *mountSearchJob) {
				defer wg.Done()
				sem <- struct{}{}
				defer func() { <-sem }()
				sctx, cancel := context.WithTimeout(ctx, 8*time.Second)
				defer cancel()
				sp := p
				// 远程只取首页：此前每个远程各自按 StartIndex 分页，拼接后
				// 又被 sliceSearchItems 再切一次——分页被二次偏移，远程结果
				// 首屏不可见、翻页错位。合并后由 sliceSearchItems 单点分页。
				sp.StartIndex = 0
				sp.ParentID = "" // RemoteSearchMount 内部设 ParentId
				remote, rerr := e.remote.RemoteSearchMount(sctx, job.mount, job.acct, sp)
				if rerr != nil {
					if e.log != nil {
						e.log.Warn("remote emby search failed",
							zap.String("account", job.acct.Name), zap.Error(rerr))
					}
					return
				}
				fetched[job.idx] = &remoteReply{acct: job.acct, envelope: remote}
			}(job)
		}
		wg.Wait()
		for _, r := range fetched {
			if r != nil {
				replies = append(replies, r)
			}
		}
	}
	items := make([]any, 0, len(localItemsAsAny(local))+len(replies)*p.Limit)
	items = append(items, localItemsAsAny(local)...)
	for _, reply := range replies {
		if err := e.mergeRemoteUserData(ctx, p.UserID, reply.envelope); err != nil {
			return nil, err
		}
		items = append(items, remoteItemsAsAny(reply.envelope)...)
	}
	return sliceSearchItems(items, p), nil
}

// remoteItemsAsAny 提取远程载荷的 Items 列表（兼容 []any 与 []map 形态）。
func remoteItemsAsAny(envelope map[string]any) []any {
	if envelope == nil {
		return nil
	}
	if raw, ok := envelope["Items"].([]any); ok {
		return raw
	}
	if rawMap, ok := envelope["Items"].([]map[string]any); ok {
		converted := make([]any, 0, len(rawMap))
		for _, m := range rawMap {
			converted = append(converted, any(m))
		}
		return converted
	}
	return nil
}

func localItemsAsAny(envelope map[string]any) []any {
	if envelope == nil {
		return nil
	}
	if raw, ok := envelope["Items"].([]any); ok {
		return raw
	}
	if raw, ok := envelope["Items"].([]map[string]any); ok {
		converted := make([]any, 0, len(raw))
		for _, m := range raw {
			converted = append(converted, any(m))
		}
		return converted
	}
	return nil
}

// sliceSearchItems 对合并结果按请求排序做简单归类后分页。远程返回已按远程
// 排序规则排好，这里保持稳定顺序，只做首/尾切片，避免过度重排造成分页跳动。
func sliceSearchItems(items []any, p ItemsParams) map[string]any {
	total := len(items)
	if p.StartIndex >= total {
		return map[string]any{"Items": []any{}, "TotalRecordCount": total, "StartIndex": p.StartIndex}
	}
	end := minInt(p.StartIndex+p.Limit, total)
	return map[string]any{"Items": items[p.StartIndex:end], "TotalRecordCount": total, "StartIndex": p.StartIndex}
}
