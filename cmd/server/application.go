package main

import (
	"context"
	"fmt"
	"os"
	"sync"
	"time"

	"go.uber.org/zap"

	"github.com/truewhile/MeBox/internal/config"
	"github.com/truewhile/MeBox/internal/database"
	"github.com/truewhile/MeBox/internal/helper"
	"github.com/truewhile/MeBox/internal/repository"
	"github.com/truewhile/MeBox/internal/service"
)

// application owns the long-running MeBox server and all resources created
// during startup. Platform entry points decide how the application is
// controlled: a console signal loop or a Windows notification-area icon.
type application struct {
	cfg              *config.Config
	logger           *zap.Logger
	embyCompatLogger *zap.Logger
	serverManager    *serverManager
	services         *service.Container

	closeMu     sync.Mutex
	closeFuncs  []func()
	shutdown    sync.Once
	shutdownErr error
}

func newApplication() (*application, error) {
	cfg, err := config.Load()
	if err != nil {
		return nil, fmt.Errorf("config load failed: %w", err)
	}

	logger, closeLogger, err := newLoggerWithCloser(cfg)
	if err != nil {
		return nil, fmt.Errorf("logger init failed: %w", err)
	}
	// 服务层有拿不到 *zap.Logger 的包级函数（例如本地头像 id 索引的降级日志），
	// 它们走 zap.L()；把应用 logger 接到全局，这类诊断日志才不会落进空实现。
	zap.ReplaceGlobals(logger)

	app := &application{
		cfg:        cfg,
		logger:     logger,
		closeFuncs: []func(){closeLogger},
	}
	if err := app.start(); err != nil {
		app.closeLoggers()
		return nil, err
	}
	return app, nil
}

func (a *application) start() error {
	embyCompatLogger, closeEmbyCompatLogger, err := newEmbyCompatLogger(a.cfg)
	if err != nil {
		a.logger.Error("Emby compatibility logger init failed", zap.Error(err))
		return fmt.Errorf("Emby compatibility logger init failed: %w", err)
	}
	a.embyCompatLogger = embyCompatLogger
	a.addCloser(closeEmbyCompatLogger)

	appVersion := effectiveVersion(version)
	a.logger.Info("starting MeBox",
		zap.String("version", appVersion),
		zap.Int("port", a.cfg.App.Port),
		zap.String("data_dir", a.cfg.App.DataDir),
		zap.String("emby_compat_log", embyCompatLogPath(a.cfg)),
	)

	for _, dir := range []string{a.cfg.App.DataDir, a.cfg.Cache.CacheDir} {
		if err := os.MkdirAll(dir, 0o750); err != nil {
			a.logger.Error("create dir failed", zap.String("dir", dir), zap.Error(err))
			return fmt.Errorf("create dir %s failed: %w", dir, err)
		}
	}

	if err := database.ApplyPendingSQLiteRestore(context.Background(), a.cfg, a.logger); err != nil {
		return fmt.Errorf("apply pending database restore: %w", err)
	}
	db, err := database.Open(a.cfg, a.logger)
	if err != nil {
		a.logger.Error("database open failed", zap.Error(err))
		return fmt.Errorf("database open failed: %w", err)
	}
	if err := waitForDatabase(db, a.logger); err != nil {
		a.logger.Error("database not ready", zap.Error(err))
		return fmt.Errorf("database not ready: %w", err)
	}
	if err := database.AutoMigrateWithConfig(db, a.cfg, a.logger); err != nil {
		a.logger.Error("auto-migrate failed", zap.Error(err))
		return fmt.Errorf("auto-migrate failed: %w", err)
	}
	if err := database.MigrateSQLiteToCurrentIfNeeded(a.cfg, db, a.logger); err != nil {
		a.logger.Error("sqlite to postgres migration failed", zap.Error(err))
		return fmt.Errorf("sqlite to postgres migration failed: %w", err)
	}

	repos := repository.New(db)
	service.ApplyRuntimeSettings(context.Background(), a.cfg, repos, a.logger)
	applyCPUThreadLimit(a.cfg, a.logger)
	a.services = service.NewWithVersion(a.cfg, a.logger, repos, appVersion)

	// 一次性清洗历史脏数据: 老版本把单集 episode id / 单集名写进整剧字段, 导致
	// 同一部剧被拆成多张单集卡。清空被污染的字段并重置为 pending(借后续重刮修正)。
	if cleaned, err := a.services.NormalizePollutedEpisodeMetadata(context.Background()); err != nil {
		a.logger.Warn("polluted episode metadata cleanup failed", zap.Error(err))
	} else if cleaned > 0 {
		a.logger.Info("polluted episode metadata cleanup completed", zap.Int("media_count", cleaned))
	}

	// 一次性删除旧版解析误写的「整集片头/回顾」区间（end_ms <= start_ms），
	// 否则升级后播放器仍会一开播就弹跳过按钮。
	if cleaned, err := a.services.NormalizeImpossibleSegments(context.Background()); err != nil {
		a.logger.Warn("impossible skip segment cleanup failed", zap.Error(err))
	} else if cleaned > 0 {
		a.logger.Info("impossible skip segments removed", zap.Int("rows", cleaned))
	}

	// 一次性补扫 media_people 的孤儿关系行：历史版本的删媒体路径没有级联删除
	// 这张表，每批扫描都会长出一批指向已删媒体的行。级联删除修好后这里兜底，
	// 幂等（setting 标记）。
	if cleaned, err := a.services.CleanupOrphanMediaPeople(context.Background()); err != nil {
		a.logger.Warn("orphan media_people cleanup failed", zap.Error(err))
	} else if cleaned > 0 {
		a.logger.Info("removed orphan media_people rows", zap.Int("rows", cleaned))
	}

	// 一次性把历史刷新令牌绑定到补建的认证会话：老版本网页登录不建会话，
	// 刷新令牌的 auth_session_id 一直为空，导致无法按会话批量登出 / 审计。
	// 只补会话行、不删令牌，幂等（setting 标记）。
	if bound, err := a.services.BackfillRefreshTokenAuthSessions(context.Background()); err != nil {
		a.logger.Warn("refresh token auth session backfill failed", zap.Error(err))
	} else if bound > 0 {
		a.logger.Info("refresh tokens bound to auth sessions", zap.Int("token_count", bound))
	}

	// 一次性回填关系行的 TMDb 人员 ID：关系行是在人员还没有 tmdb id 时写入的，
	// 收养之后没人回写，media_people.tmdb_person_id 会永远停在 0。
	if updated, err := a.services.BackfillMediaPersonTMDBIDs(context.Background()); err != nil {
		a.logger.Warn("media_people tmdb_person_id backfill failed", zap.Error(err))
	} else if updated > 0 {
		a.logger.Info("media_people tmdb_person_id backfilled", zap.Int("rows", updated))
	}

	// 存量库的一次性多段归组：升级后不主动扫描也能把已有 cd2/Part2 归到主条目。
	if updated, err := a.services.BackfillMediaParts(context.Background()); err != nil {
		a.logger.Warn("media parts backfill failed", zap.Error(err))
	} else if updated > 0 {
		a.logger.Info("media parts backfilled", zap.Int("rows", updated))
	}

	if err := a.services.Auth.SeedAdmin(context.Background()); err != nil {
		a.logger.Warn("seed admin failed", zap.Error(err))
	}
	router := buildRouter(a.cfg, a.logger, a.embyCompatLogger, a.services)
	a.serverManager = newServerManager(a.cfg, a.logger, router)
	a.services.ReloadHTTPServer = a.serverManager.Reload
	if err := a.serverManager.Start(); err != nil {
		a.logger.Error("listen failed", zap.Error(err))
		return fmt.Errorf("listen failed: %w", err)
	}

	// 后台预热 Emby 列表缓存：冷启动时 /Views 约 2.5 s、/Items/Counts 约 1 s、
	// 首次进库还要建折叠顺序表 1.5–2.4 s；热起来只要 5–30 ms。
	// 用 helper.Go（带 recover）：后台优化不该成为新的崩溃面。
	// 超时上下文从服务自身派生，进程关闭时预热随即停止，不会在日志文件关掉后
	// 继续写盘把文件重建出来。
	helper.Go(a.logger, "services.embyWarmup", func() {
		base := a.services.Context()
		if base == nil {
			base = context.Background()
		}
		warmCtx, cancel := context.WithTimeout(base, 3*time.Minute)
		defer cancel()
		select {
		case <-warmCtx.Done():
			return
		case <-time.After(500 * time.Millisecond):
		}
		a.services.WarmupEmbyCaches(warmCtx)
	})

	go func() {
		scheme := "http"
		if a.cfg.App.HTTPSEnabled {
			scheme = "https"
		}
		if publicIP := getPublicIP(3 * time.Second); publicIP != "" {
			a.logger.Info("server public endpoint",
				zap.String("public", fmt.Sprintf("%s://%s:%d", scheme, publicIP, a.cfg.App.Port)),
			)
		}
	}()
	helper.Go(a.logger, "services.boot", a.services.Boot)
	return nil
}

// Shutdown is idempotent and safe to call from both the tray handler and the
// systray exit callback.
func (a *application) Shutdown() error {
	a.shutdown.Do(func() {
		a.logger.Info("shutdown requested")

		ctx, cancel := context.WithTimeout(context.Background(), 15*time.Second)
		if a.serverManager != nil {
			if err := a.serverManager.Shutdown(ctx); err != nil {
				a.shutdownErr = err
				a.logger.Error("graceful shutdown failed", zap.Error(err))
			}
		}
		cancel()

		if a.services != nil {
			a.services.Close()
		}
		a.logger.Info("MeBox stopped")
		_ = a.logger.Sync()
		if a.embyCompatLogger != nil {
			_ = a.embyCompatLogger.Sync()
		}
		a.closeLoggers()
	})
	return a.shutdownErr
}

func (a *application) addCloser(fn func()) {
	if fn == nil {
		return
	}
	a.closeMu.Lock()
	a.closeFuncs = append(a.closeFuncs, fn)
	a.closeMu.Unlock()
}

func (a *application) closeLoggers() {
	a.closeMu.Lock()
	closers := append([]func(){}, a.closeFuncs...)
	a.closeFuncs = nil
	a.closeMu.Unlock()

	for i := len(closers) - 1; i >= 0; i-- {
		closers[i]()
	}
}

func (a *application) localURL() string {
	config.RuntimeMu.RLock()
	scheme := "http"
	if a.cfg.App.HTTPSEnabled {
		scheme = "https"
	}
	port := a.cfg.App.Port
	config.RuntimeMu.RUnlock()
	return fmt.Sprintf("%s://127.0.0.1:%d", scheme, port)
}
