package service

import (
	"context"
	"errors"
	"strings"

	"go.uber.org/zap"

	"github.com/truewhile/MeBox/internal/config"
	"github.com/truewhile/MeBox/internal/helper"
	"github.com/truewhile/MeBox/internal/model"
	"github.com/truewhile/MeBox/internal/repository"
	"github.com/truewhile/MeBox/internal/service/cloud"
	"github.com/truewhile/MeBox/internal/service/reader"
)

type serviceContainerBuilder struct {
	cfg     *config.Config
	log     *zap.Logger
	repos   *repository.Container
	version string
	c       *Container
}

func newServiceContainer(cfg *config.Config, log *zap.Logger, repos *repository.Container, version string) *Container {
	ApplyRuntimeSettings(context.Background(), cfg, repos, log)

	builder := &serviceContainerBuilder{
		cfg:     cfg,
		log:     log,
		repos:   repos,
		version: normalizeSystemUpdateVersion(version),
		c: &Container{
			Version: normalizeSystemUpdateVersion(version),
			Cfg:     cfg,
			Log:     log,
			Repo:    repos,
		},
	}
	builder.startRealtimeServices()
	builder.initProviderServices()
	builder.initContentServices()
	builder.initAccessAndStorageServices()
	builder.initIdentityServices()
	// Telegram 在 initIdentityServices 里构建，这里把失败告警接到任务状态机上。
	builder.wireTaskNotifications()
	builder.initImageProxy()
	builder.attachRuntimeContext()
	return builder.c
}

// wireTaskNotifications 把任务失败通知接到 Telegram。必须在 Tasks 与 Telegram
// 都已构建之后调用：早于两者其一会静默漏接。
func (b *serviceContainerBuilder) wireTaskNotifications() {
	if b.c.Tasks == nil || b.c.Telegram == nil {
		return
	}
	b.c.Tasks.SetFailureNotifier(b.c.Telegram.SendToAdmin)
}

func (b *serviceContainerBuilder) startRealtimeServices() {
	b.c.WSHub = NewHub(b.log)
	helper.Go(b.log, "ws.hub", b.c.WSHub.Run)
	b.c.Tasks = NewTaskTrackerService(b.log, b.c.WSHub)
	if b.repos != nil {
		b.c.Tasks.SetPersistence(b.repos.DB)
	}
	b.c.SystemUpdate = NewSystemUpdateService(b.cfg, b.log, b.repos, b.c.Tasks, b.version)

	b.c.SSEHub = NewSSEHub(b.log)
	helper.Go(b.log, "sse.hub", b.c.SSEHub.Run)
}

func (b *serviceContainerBuilder) initProviderServices() {
	b.c.FFprobe = NewFFprobeService(b.cfg, b.log)
	b.c.Cache = NewRuntimeCacheService(b.cfg, b.log)
	b.configureMediaSearchBackend()

	b.c.Crypto = NewCryptoService(b.cfg.Secrets.JWTSecret, b.log)
	b.c.APIConfig = NewAPIConfigService(b.log, b.repos, b.c.Crypto)
	b.c.TMDb = NewTMDbProvider(b.cfg, b.log, b.c.APIConfig)
	b.c.Persons = NewPersonSyncService(b.cfg, b.log, b.repos).SetTMDbProvider(b.c.TMDb)
	// 人员查询是纯读服务，与采集解耦：HTTP 接口与 Emby 兼容层都从它拿视图。
	b.c.PersonQuery = NewPersonQueryService(b.cfg, b.log, b.repos)
	b.c.Bangumi = NewBangumiProvider(b.cfg, b.log)
	b.c.TheTVDB = NewTheTVDBProvider(b.cfg, b.log)
	b.c.Douban = NewDoubanProvider(b.cfg, b.log)
	b.c.Fanart = NewFanartProvider(b.cfg, b.log)
	b.c.RecognitionWords = NewRecognitionWordsService(b.log, b.repos)
	b.c.Danmaku = NewDanmakuService(b.log, b.repos)
	b.c.Reader = reader.NewReaderService(b.cfg, b.log, b.repos)

	adult := NewAdultProvider(b.log, b.c.APIConfig, b.repos)
	b.c.Scraper = NewScraperService(
		b.cfg, b.log, b.repos,
		b.c.TMDb, b.c.Bangumi, b.c.TheTVDB, b.c.Fanart,
		b.c.WSHub, adult,
	)
	b.c.Scraper.SetRuntimeCache(b.c.Cache)
	b.c.Scraper.SetDouban(b.c.Douban)
	// 刮削/整理/扫描写库成功后由 Scraper 触发人员采集（演职员表）。
	// 必须在 Persons 构造之后调用，否则触发点会静默空转。
	b.c.Scraper.SetPersonSync(b.c.Persons)
}

func (b *serviceContainerBuilder) configureMediaSearchBackend() {
	searchBackend := repository.NewOpenSearchMediaBackend(b.cfg.Search)
	if searchBackend == nil || b.repos == nil || b.repos.Media == nil {
		return
	}
	b.repos.Media.SetSearchBackend(searchBackend)
	if b.log != nil {
		b.log.Info("opensearch media search enabled",
			zap.String("index", b.cfg.Search.Index),
			zap.String("url", redactSensitiveURL(b.cfg.Search.OpenSearchURL)))
	}
}

func (b *serviceContainerBuilder) initContentServices() {
	b.c.Organizer = NewOrganizerService(b.cfg, b.log, b.repos)
	b.c.Organizer.SetProbe(b.c.FFprobe)
	b.c.Organizer.SetScraper(b.c.Scraper)
	// 创建云盘账号查找适配器
	cloudAccountFinder := &cloud.AccountFinderAdapter{
		FindByIDFunc: func(ctx context.Context, id string) (cloud.Account, error) {
			return b.repos.StrmAccount.FindByID(ctx, id)
		},
	}
	b.c.CloudOrganize = newCloudOrganizeService(b.repos.CloudOrganizeHistory, cloud.NewAccountConfigProvider(cloudAccountFinder, b.c.Crypto, nil), b.log)
	b.c.Transcoder = NewTranscoderService(b.cfg, b.log, b.repos, b.c.WSHub)
	b.c.Scan = NewScannerService(b.cfg, b.log, b.repos, b.c.WSHub, b.c.FFprobe, b.c.Scraper)
	b.c.Scan.SetOrganizer(b.c.Organizer)
	b.c.Scan.SetRuntimeCache(b.c.Cache)
	b.c.OrganizePipeline = NewOrganizePipelineService(b.log, b.repos, b.c.Organizer, b.c.Scan, b.c.Tasks)
	b.c.Watcher = NewWatcherService(b.log, b.repos, b.c.Scan)
	b.c.NFO = NewNFOService(b.log, b.repos)
	b.c.FileManager = NewFileManagerService(b.cfg, b.log, b.repos)
	b.c.DLNA = NewDLNAService(b.log)
	b.c.Storage = NewStorageService(b.log, b.repos)
	b.c.Emby = NewEmbyService(b.cfg, b.log, b.repos).SetTMDbProvider(b.c.TMDb).SetAdultProvider(b.c.Scraper.adult)
	// 人员接口与 Emby 的 People/Persons 共用同一份查询视图。
	b.c.Emby.SetPersonQuery(b.c.PersonQuery)
	// 发现类查询（NextUp / Similar / Genres）：Emby 兼容层与媒体库筛选共用。
	b.c.Discovery = NewMediaDiscoveryService(b.log, b.repos)
	b.c.Emby.SetDiscovery(b.c.Discovery)
	b.c.EmbyRemote = NewEmbyRemoteService(b.cfg, b.log, b.repos, b.c.Crypto).SetRuntimeCache(b.c.Cache)
	b.c.Emby.SetEmbyRemote(b.c.EmbyRemote)
	b.c.Backup = NewBackupService(b.cfg, b.log, b.repos.DB)
	b.c.Media = NewMediaService(b.cfg, b.log, b.repos).SetRuntimeCache(b.c.Cache)
	b.c.Stream = NewStreamService(b.cfg, b.log, b.repos, b.c.Transcoder)
	b.c.Playback = NewPlaybackService(b.log, b.repos).SetEmbyRemote(b.c.EmbyRemote)
	// 片头/片尾片段：播放时按需向社区库补齐并落库，供下次直接命中。
	// 三个源都注册，具体用哪个由设置项 segment.source 决定（默认 theintrodb）。
	b.c.Segments = NewMediaSegmentService(b.log, b.repos).
		SetIntroDB(NewIntroDBService(b.log)).
		SetIntroDBApp(NewIntroDBAppService(b.log)).
		SetTODb(NewTODbService(b.log)).
		// IntroDB 只认 IMDb id，需要经 TMDb 的 external_ids 解析。
		SetIMDbResolver(b.c.TMDb)
	b.c.Subtitle = NewSubtitleService(b.cfg, b.log, b.repos)
	b.c.Profile = NewProfileService(b.log, b.repos)
	b.c.Audit = NewAuditService(b.log, b.repos)
	b.c.Strm = NewStrmService(b.cfg, b.log, b.repos, b.c.Crypto)
	// 115 云下载：依赖 Strm（复用其 115 客户端与同步入口）、Scan（媒体库扫描）、
	// Scraper（自动刮削）。必须在三者都构造完成之后创建。
	b.c.CloudDownload = NewCloudDownloadService(b.log, b.repos, b.c.Strm, b.c.Scan, b.c.Scraper)
	// 同步完成 → 云下载后处理（扫描/刮削）。回调里会再调 IsSyncRunning/StartSync，
	// 所以 hook 必须在 Strm 完全就绪后注册。
	b.c.Strm.SetSyncFinishHook(b.c.CloudDownload.onStrmSyncFinished)
	b.c.Cloud115 = NewCloud115PlaybackService(b.cfg, b.log, b.repos, b.c.Strm)
	// 本地 HLS 档位的可用性取决于 ffmpeg 是否可用；未注入时按不可用处理。
	b.c.Cloud115.SetTranscoder(b.c.Transcoder)
	// ffmpeg/ffprobe 一键下载安装（data/tools/ffmpeg/）。
	b.c.FFTools = NewFFmpegToolsService(b.cfg, b.log, b.repos)
	// 弹幕 hash 识别需要把 strm 指向解析成可拉取的直链/本地路径。
	b.c.Danmaku.SetStrmResolver(b.c.Strm.ResolvePlay)
	// STRM 直连失败后的 HLS 转码：把 .strm 解析成 ffmpeg 可读取的本地路径或 HTTP 直链。
	b.c.Transcoder.SetStrmPlayTargetResolver(b.c.Strm.ResolvePlayTarget)
	b.c.Transcoder.SetProbe(b.c.FFprobe)
	b.c.Subtitle.SetStrmPlayTargetResolver(b.c.Strm.ResolvePlayTarget)
	// 播放时的媒体信息提取（ffprobe 章节 → 跳过片头/片尾）：完全异步，播放链路
	// 只读缓存。换链复用与转码/字幕同一条路径，避免 CDN 防盗链 403。
	b.c.MediaProbe = NewMediaProbeService(b.log, b.repos, b.c.FFprobe).
		SetPlayTargetResolver(b.c.Strm.ResolvePlayTargetWithUA)
	b.c.Segments.SetProbe(b.c.MediaProbe)
	// 播放链路：/Videos/{id}/stream 与 /api/stream/{id} 在服务端完成换链后直接
	// 302 到最终直链，客户端少跟随一次 302（高延迟线路上省一个往返）。
	b.c.Stream.SetStrmPlayTargetResolver(b.c.Strm.ResolvePlayTargetWithUA)
	// 弹幕识别需要把远程 Emby 条目解析为 Media 元数据及可拉取前 16MB 的直链 URL。
	if b.c.EmbyRemote != nil {
		b.c.Danmaku.SetRemoteMediaResolver(b.resolveDanmakuRemoteMedia)
	}
}

// resolveDanmakuRemoteMedia 把远程 Emby 伪 ID 解析成弹幕识别要用的 Media 与直链 URL。
//
// 目录类条目（整部剧/季/目录）自身没有媒体源，拿它的 ID 去请求远程
// /Videos/{id}/stream 只会回 500（Unable to cast object of type 'Series' to type
// 'IHasMediaSources'），哈希层于是每次都在这里白白失败、退回按文件名搜索。所以先按
// 与 /api/stream 相同的规则回落到第一集：算出来的哈希对得上真正播放的那条流，元数据
// （时长、文件名）也才是播放中那一集的。
func (b *serviceContainerBuilder) resolveDanmakuRemoteMedia(ctx context.Context, encodedID string) (*model.Media, string, error) {
	mountID, remoteID, ok := DecodeEmbyRemoteID(encodedID)
	if !ok {
		return nil, "", errors.New("invalid emby remote id")
	}
	mount, acct, err := b.c.EmbyRemote.ResolveMount(ctx, mountID)
	if err != nil || mount == nil || acct == nil {
		if err != nil {
			return nil, "", err
		}
		return nil, "", errors.New("emby mount or account not found")
	}
	playable := b.c.EmbyRemote.PlayableRemoteID(ctx, acct, remoteID)
	if strings.TrimSpace(playable) == "" {
		playable = remoteID
	}
	m, err := b.c.EmbyRemote.RemoteMediaDetail(ctx, mount, acct, playable)
	if err != nil || m == nil {
		return nil, "", err
	}
	streamURL, _ := b.c.EmbyRemote.WebStreamURL(ctx, acct, playable)
	return m, streamURL, nil
}

func (b *serviceContainerBuilder) initAccessAndStorageServices() {
	b.c.PlayProfiles = NewPlayProfileService(b.log, b.repos)
	b.c.Permissions = NewPermissionService(b.log, b.repos)
	b.c.Database = NewDatabaseAdminService(b.cfg, b.log, b.repos, b.repos.DB)
	// TMDb 落库 IP 名单的维护（自动发现 / 手动选取 / 定期自维护）。
	b.c.NetxAdmin = NewNetxAdminService(b.cfg, b.log, b.repos)
	b.c.Emby.SetRuntimeCache(b.c.Cache)
	b.c.Emby.SetSubtitleService(b.c.Subtitle)
	b.c.Emby.SetDiscovery(b.c.Discovery)
	b.c.Scheduler = NewSchedulerService(
		b.log, b.repos, b.c.Scan, b.c.Transcoder,
		b.c.Organizer, b.c.WSHub, b.cfg.Cache.CacheDir,
	)
	b.c.Scheduler.SetTaskTracker(b.c.Tasks)
	b.c.Scheduler.SetBackupService(b.c.Backup)
	b.c.Scheduler.SetOrganizePipeline(b.c.OrganizePipeline)
	b.c.Scheduler.SetCloudDownload(b.c.CloudDownload)
	b.c.Scheduler.SetSegments(b.c.Segments)
	b.c.Scheduler.SetCacheCleanupPolicyProvider(func() CacheCleanupPolicy {
		if b.cfg == nil {
			return CacheCleanupPolicy{}
		}
		policy := CacheCleanupPolicy{
			TotalBytes: int64(b.cfg.Cache.ImagesMaxSizeMB) * 1024 * 1024,
		}
		if b.cfg.Cache.ImagesOriginalsMaxSizeMB > 0 {
			policy.OriginalsBytes = int64(b.cfg.Cache.ImagesOriginalsMaxSizeMB) * 1024 * 1024
		}
		return policy
	})
	// 阅读正文缓存清理：由阅读模块自己按 TTL + 容量 LRU 淘汰（见 reader_content_cache.go）。
	if b.c.Reader != nil {
		b.c.Scheduler.SetReaderContentCleaner(b.c.Reader.PruneContentCache)
	}
	if b.cfg != nil {
		b.c.Scheduler.SetReaderFilesTTL(b.cfg.Cache.ReaderFilesTTLHours)
	}
}

func (b *serviceContainerBuilder) initIdentityServices() {
	b.c.Token = NewTokenService(b.cfg, b.log, b.repos)
	b.c.AuthSessions = NewAuthSessionService(b.log, b.repos)
	b.c.ServerIdentity = NewServerIdentityService(b.repos, b.version)
	// 刷新令牌轮换时必须校验所属会话仍然有效，否则被踢设备可以用旧刷新
	// 令牌换出新令牌。
	b.c.Token.SetSessionValidator(func(ctx context.Context, sessionID, userID string) error {
		_, err := b.c.AuthSessions.Validate(ctx, sessionID, userID)
		return err
	})
	b.c.Auth = NewAuthService(b.cfg, b.log, b.repos, b.c.Token, b.c.Permissions)
	b.c.Auth.SetAuthSessionService(b.c.AuthSessions)
	b.c.Sessions = NewSessionTrackerService(b.log)
	b.c.Device = NewDeviceService(b.log, b.repos)
	b.c.Device.SetSessionTracker(b.c.Sessions)
	b.c.Device.SetAuthSessionService(b.c.AuthSessions)
	// Telegram 通知：未启用时 Start 不会占用 goroutine，SendToUser 静默跳过。
	b.c.Telegram = NewTelegramService(b.log, b.repos)
	b.c.Device.SetNotifier(b.c.Telegram.SendToUser)
	b.c.Device.SetAdminNotifier(b.c.Telegram.SendToAdmin)
	// 账号到期巡检：只负责发现与去重，发送复用同一个 Telegram 通道。
	b.c.TelegramExpiry = NewTelegramExpiryWatcher(b.log, b.repos)
	b.c.TelegramExpiry.SetUserNotifier(b.c.Telegram.SendToUser)
	// SetExpiryWatcher must run AFTER TelegramExpiry is constructed.
	b.c.Scheduler.SetExpiryWatcher(b.c.TelegramExpiry)
	b.c.ApiConfig = NewApiConfigService(b.cfg, b.log, b.repos, b.c.Crypto)
}

func (b *serviceContainerBuilder) initImageProxy() {
	b.c.ImageProxy = NewImageProxy(b.cfg, b.log)
	b.c.ImageProxy.SetLibraryRootsProvider(b.libraryRoots)
	// 放行名单 = 远程 Emby 挂载主机 + 用户显式配置的内网服务地址。
	//
	// 只放行挂载主机是不够的：MetaTube 这类刮削后端会把「容器服务名」写进
	// poster_url（现场：http://mebox-metatube-1:8081），连接层 SSRF 校验会把
	// 每一次封面回源都拒掉，前端长期只拿到占位图。名单本身有 30s 缓存，
	// 所以管理员改完设置无需重启即可生效。
	b.c.ImageProxy.SetAllowedRemoteHostsProvider(func() []string {
		var mounts []string
		if b.c.EmbyRemote != nil {
			mounts = b.c.EmbyRemote.ConfiguredRemoteHosts(context.Background())
		}
		services := configuredServiceImageHostsFromRepo(context.Background(), b.repos)
		return mergeImageProxyAllowedHosts(mounts, services)
	})
	if b.c.EmbyRemote != nil {
		// 远程 Emby 的图片 URL 会带着签发时的 api_key 长期缓存/下发；轮换后
		// URL 里的旧值必然过期。回源时改用账号当前 token，并在上游 401/403 时
		// 重新登录一次再重试，封面图不再依赖人工改账号。
		b.c.ImageProxy.SetRemoteEmbyAuthProvider(func(ctx context.Context, host string) (string, bool) {
			return b.c.EmbyRemote.RemoteEmbyImageTokenForHost(ctx, host)
		})
		b.c.ImageProxy.SetRemoteEmbyAuthRefresher(func(ctx context.Context, host string) (string, error) {
			return b.c.EmbyRemote.RefreshRemoteEmbyImageTokenForHost(ctx, host)
		})
	}
	b.c.Scan.SetImageProxy(b.c.ImageProxy)
	b.c.Scraper.SetImageProxy(b.c.ImageProxy)
}

func (b *serviceContainerBuilder) libraryRoots() []string {
	libs, err := b.repos.Library.List(context.Background())
	if err != nil {
		return nil
	}
	roots := make([]string, 0, len(libs))
	for _, l := range libs {
		if len(l.Roots) > 0 {
			for _, root := range l.Roots {
				if !root.Enabled || strings.TrimSpace(root.Path) == "" {
					continue
				}
				roots = append(roots, resolveMappedDestinationPath(root.Path))
			}
			continue
		}
		if strings.TrimSpace(l.Path) != "" {
			roots = append(roots, resolveMappedDestinationPath(l.Path))
		}
	}
	return roots
}

func (b *serviceContainerBuilder) attachRuntimeContext() {
	b.c.stopCtx, b.c.stopCancel = context.WithCancel(context.Background())
}
