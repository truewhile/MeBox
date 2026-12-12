package main

import (
	"context"
	"fmt"
	"os"
	"path/filepath"
	"strings"
	"testing"

	"go.uber.org/zap"

	"github.com/truewhile/MeBox/internal/config"
)

func TestProductionLoggerWritesConfiguredInfoToAppLogAndSplitsWarnError(t *testing.T) {
	dir := t.TempDir()
	cfg := &config.Config{}
	cfg.App.DataDir = dir
	cfg.Logging.Level = "info"
	cfg.Logging.Format = "json"
	cfg.Logging.OutputPath = filepath.Join(dir, "logs")
	cfg.Logging.EnableRotation = true
	cfg.Logging.MaxSizeMB = 1
	cfg.Logging.MaxBackups = 2

	log, closeFn, err := newLoggerWithCloser(cfg)
	if err != nil {
		t.Fatal(err)
	}
	defer closeFn()
	log.Info("info should be stored")
	log.Warn("warning only", zap.String("kind", "warn"))
	log.Error("error only", zap.String("kind", "error"))
	_ = log.Sync()

	appBytes, err := os.ReadFile(filepath.Join(dir, "logs", "app.log"))
	if err != nil {
		t.Fatal(err)
	}
	warnBytes, err := os.ReadFile(filepath.Join(dir, "logs", "warn.log"))
	if err != nil {
		t.Fatal(err)
	}
	errorBytes, err := os.ReadFile(filepath.Join(dir, "logs", "error.log"))
	if err != nil {
		t.Fatal(err)
	}
	appLog := string(appBytes)
	warnLog := string(warnBytes)
	errorLog := string(errorBytes)
	if !strings.Contains(appLog, "info should be stored") ||
		!strings.Contains(appLog, "warning only") ||
		!strings.Contains(appLog, "error only") {
		t.Fatalf("app log should contain all enabled levels: %s", appLog)
	}
	if strings.Contains(warnLog, "info should be stored") || strings.Contains(errorLog, "info should be stored") {
		t.Fatal("split warn/error logs should not contain info")
	}
	if !strings.Contains(warnLog, "warning only") || strings.Contains(warnLog, "error only") {
		t.Fatalf("warn log not isolated: %s", warnLog)
	}
	if !strings.Contains(errorLog, "error only") || strings.Contains(errorLog, "warning only") {
		t.Fatalf("error log not isolated: %s", errorLog)
	}
}

func TestProductionLoggerDefaultsToWarnInAppLog(t *testing.T) {
	dir := t.TempDir()
	cfg := &config.Config{}
	cfg.App.DataDir = dir
	cfg.Logging.Format = "json"
	cfg.Logging.OutputPath = filepath.Join(dir, "logs")
	cfg.Logging.EnableRotation = true

	log, closeFn, err := newLoggerWithCloser(cfg)
	if err != nil {
		t.Fatal(err)
	}
	defer closeFn()
	log.Info("info should stay quiet by default")
	log.Warn("warning should be stored")
	_ = log.Sync()

	appBytes, err := os.ReadFile(filepath.Join(dir, "logs", "app.log"))
	if err != nil {
		t.Fatal(err)
	}
	appLog := string(appBytes)
	if strings.Contains(appLog, "info should stay quiet by default") {
		t.Fatalf("default logger should not store info: %s", appLog)
	}
	if !strings.Contains(appLog, "warning should be stored") {
		t.Fatalf("default logger should store warn: %s", appLog)
	}
}

// 生产样本回归：带 api_key 的上游错误（Go 的 *url.Error 会带上整条 URL）
// 落到 app.log/warn.log 时必须已打码，且级别分文件的行为不变。
func TestProductionLoggerRedactsSecretsInErrorFields(t *testing.T) {
	dir := t.TempDir()
	cfg := &config.Config{}
	cfg.App.DataDir = dir
	cfg.Logging.Level = "info"
	cfg.Logging.Format = "json"
	cfg.Logging.OutputPath = filepath.Join(dir, "logs")
	cfg.Logging.EnableRotation = true
	cfg.Logging.MaxSizeMB = 1
	cfg.Logging.MaxBackups = 2

	log, closeFn, err := newLoggerWithCloser(cfg)
	if err != nil {
		t.Fatal(err)
	}
	defer closeFn()

	err = fmt.Errorf(`fetch tmdb details 254750: Get "https://api.tmdb.org/3/tv/254750?api_key=8f14e45fceea167a5a36dedd4bea2543&append_to_response=credits": %w`, context.DeadlineExceeded)
	log.Warn("补采媒体演职员失败",
		zap.String("media_id", "abc"),
		zap.Int("tmdb_id", 254750),
		zap.String("media_type", "tv"),
		zap.Error(err))
	log.Info("info should not leak", zap.String("u", "https://x/y?token=info-secret"))
	_ = log.Sync()

	warnBytes, readErr := os.ReadFile(filepath.Join(dir, "logs", "warn.log"))
	if readErr != nil {
		t.Fatal(readErr)
	}
	appBytes, readErr := os.ReadFile(filepath.Join(dir, "logs", "app.log"))
	if readErr != nil {
		t.Fatal(readErr)
	}
	warnLog, appLog := string(warnBytes), string(appBytes)

	for _, leaked := range []string{"8f14e45fceea167a5a36dedd4bea2543", "info-secret"} {
		if strings.Contains(warnLog, leaked) || strings.Contains(appLog, leaked) {
			t.Fatalf("密钥 %q 落盘未脱敏: warn=%s app=%s", leaked, warnLog, appLog)
		}
	}
	if !strings.Contains(warnLog, "api_key=***") {
		t.Fatalf("键名/占位符丢失: %s", warnLog)
	}
	for _, keep := range []string{"254750", "append_to_response=credits", "media_type"} {
		if !strings.Contains(warnLog, keep) {
			t.Fatalf("排查信息 %q 丢失: %s", keep, warnLog)
		}
	}
	// 级别路由回归：info 不该进 warn.log
	if strings.Contains(warnLog, "info should not leak") {
		t.Fatalf("warn.log 收到了 info: %s", warnLog)
	}
}

func TestRotatingFileWriterCapsFileSize(t *testing.T) {
	path := filepath.Join(t.TempDir(), "app.log")
	writer, err := newRotatingFileWriter(path, config.LoggingConfig{
		EnableRotation: true,
		MaxSizeMB:      1,
		MaxBackups:     2,
	})
	if err != nil {
		t.Fatal(err)
	}
	defer writer.Close()
	chunk := strings.Repeat("x", 700*1024)
	if _, err := writer.Write([]byte(chunk)); err != nil {
		t.Fatal(err)
	}
	if _, err := writer.Write([]byte(chunk)); err != nil {
		t.Fatal(err)
	}
	if _, err := os.Stat(path + ".1"); err != nil {
		t.Fatalf("expected rotated backup: %v", err)
	}
	_ = writer.Sync()
}

func TestEmbyCompatLoggerWritesDedicatedFile(t *testing.T) {
	dir := t.TempDir()
	cfg := &config.Config{}
	cfg.App.DataDir = dir
	cfg.Logging.Format = "json"
	cfg.Logging.OutputPath = filepath.Join(dir, "logs")
	cfg.Logging.EnableRotation = true
	cfg.Logging.MaxSizeMB = 1
	cfg.Logging.MaxBackups = 2

	log, closeFn, err := newEmbyCompatLogger(cfg)
	if err != nil {
		t.Fatal(err)
	}
	log.Info("emby request", zap.String("client", "Infuse"))
	_ = log.Sync()
	closeFn()

	path := filepath.Join(dir, "logs", "emby-compat.log")
	data, err := os.ReadFile(path)
	if err != nil {
		t.Fatal(err)
	}
	if !strings.Contains(string(data), "emby request") || !strings.Contains(string(data), "Infuse") {
		t.Fatalf("dedicated Emby log missing request data: %s", data)
	}
	if _, err := os.Stat(filepath.Join(dir, "logs", "app.log")); !os.IsNotExist(err) {
		t.Fatalf("Emby logger must not write app.log, stat err=%v", err)
	}
}
