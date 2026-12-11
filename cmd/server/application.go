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
	loggerCloser     func()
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

	app := &application{
		cfg:          cfg,
		logger:       logger,
		loggerCloser: closeLogger,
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
	// logger 在数据库打开之前就建好了（数据库自己的日志依赖它），那时读不到
	// settings 表里的 log.level。这里把启动前的级别记下来，应用完持久化设置
	// 后按需重建一次；改动 log.level 之后仍然要重启进程才生效（不做热更新）。
	logLevelBefore := a.cfg.Logging.Level
	service.ApplyRuntimeSettings(context.Background(), a.cfg, repos, a.logger)
	a.applyLogLevelSetting(logLevelBefore)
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

// applyLogLevelSetting 让持久化设置 log.level 在本次启动内生效。
//
// 启动顺序决定了必须在这里补一次：logger 在 config.Load 之后、数据库打开
// 之前创建，而 log.level 存在 settings 表里，只有建库后读得到。若级别与
// 启动时不同就重建 logger；改动设置本身不热更新，用户改完需要重启进程
// （下次启动读到的就是新值）。
//
// 旧 logger 不在这里关闭：重建之前已经有组件拿到了旧指针（例如 gorm 的
// 数据库日志），立刻关掉会让它们的日志写进已关闭的文件句柄。旧句柄登记到
// closeFuncs，随进程退出统一关闭，两边写的是同一批文件，不会丢日志。
func (a *application) applyLogLevelSetting(levelBefore string) {
	if !logLevelWouldChange(levelBefore, a.cfg.Logging.Level) {
		return
	}
	logger, closeLogger, err := newLoggerWithCloser(a.cfg)
	if err != nil {
		a.logger.Warn("rebuild logger for log.level setting failed",
			zap.String("level", a.cfg.Logging.Level),
			zap.String("previous", levelBefore),
			zap.Error(err))
		return
	}
	oldLogger, oldCloser := a.logger, a.loggerCloser
	a.logger, a.loggerCloser = logger, closeLogger
	if oldLogger != nil {
		_ = oldLogger.Sync()
	}
	a.addCloser(oldCloser)
	a.logger.Info("log level setting applied",
		zap.String("level", a.cfg.Logging.Level),
		zap.String("previous", levelBefore))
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
	if a.loggerCloser != nil {
		closers = append(closers, a.loggerCloser)
		a.loggerCloser = nil
	}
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
