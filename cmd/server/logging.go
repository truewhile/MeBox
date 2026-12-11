package main

import (
	"os"
	"path/filepath"
	"strings"

	"go.uber.org/zap"
	"go.uber.org/zap/zapcore"

	"github.com/truewhile/MeBox/internal/config"
)

// defaultLogLevel 是未显式配置级别时的默认值。
//
// 必须是 info：播放链路（strm redirect cache_hit / cache_miss /
// unavailable、http 请求、strm sync 汇总）这些关键诊断事件都是 Info 级。
// 早期默认 warn 的结果是 app.log 里一条 info 都没有，排查时看起来像
// 代码根本没跑。
const defaultLogLevel = "info"

// newLogger 根据 cfg.Logging 构建 Zap。
func newLogger(cfg *config.Config) (*zap.Logger, error) {
	log, _, err := newLoggerWithCloser(cfg)
	return log, err
}

func newLoggerWithCloser(cfg *config.Config) (*zap.Logger, func(), error) {
	if cfg.App.Debug {
		log, err := zap.NewDevelopment()
		return log, func() {}, err
	}
	level, invalidLevel := configuredLogLevel(cfg.Logging.Level)
	encoderCfg := zap.NewProductionEncoderConfig()
	encoderCfg.EncodeTime = zapcore.ISO8601TimeEncoder
	var encoder zapcore.Encoder
	if strings.EqualFold(strings.TrimSpace(cfg.Logging.Format), "console") {
		encoder = zapcore.NewConsoleEncoder(encoderCfg)
	} else {
		encoder = zapcore.NewJSONEncoder(encoderCfg)
	}
	cores := []zapcore.Core{
		zapcore.NewCore(encoder, zapcore.Lock(os.Stdout), level),
	}
	var closers []func() error
	appPath, warnPath, errorPath := logFilePaths(cfg)
	if appPath != "" {
		appWriter, err := newRotatingFileWriter(appPath, cfg.Logging)
		if err != nil {
			return nil, nil, err
		}
		cores = append(cores, zapcore.NewCore(encoder, appWriter, level))
		closers = append(closers, appWriter.Close)
	}
	if warnPath != "" {
		warnWriter, err := newRotatingFileWriter(warnPath, cfg.Logging)
		if err != nil {
			return nil, nil, err
		}
		cores = append(cores, zapcore.NewCore(encoder, warnWriter, zap.LevelEnablerFunc(func(lvl zapcore.Level) bool {
			return lvl == zapcore.WarnLevel && level.Enabled(lvl)
		})))
		closers = append(closers, warnWriter.Close)
	}
	if errorPath != "" {
		errorWriter, err := newRotatingFileWriter(errorPath, cfg.Logging)
		if err != nil {
			return nil, nil, err
		}
		cores = append(cores, zapcore.NewCore(encoder, errorWriter, zap.LevelEnablerFunc(func(lvl zapcore.Level) bool {
			return lvl >= zapcore.ErrorLevel && level.Enabled(lvl)
		})))
		closers = append(closers, errorWriter.Close)
	}
	closeFn := func() {
		for _, c := range closers {
			_ = c()
		}
	}
	logger := zap.New(zapcore.NewTee(cores...), zap.AddCaller(), zap.AddStacktrace(zapcore.ErrorLevel), zap.ErrorOutput(zapcore.Lock(os.Stderr)))
	if invalidLevel != "" {
		// 非法级别回落到 info 而不是静默按 warn 跑：级别写错时最需要日志，
		// 静默降级会让「日志里什么都没有」再次变成排查黑洞。
		logger.Warn("invalid log level, falling back to info",
			zap.String("value", invalidLevel),
			zap.String("fallback", defaultLogLevel))
	}
	return logger, closeFn, nil
}

// normalizeLogLevel 把配置值收敛到 debug|info|warn|error。
// 空字符串按默认 info 处理；第二个返回值表示原始值是否合法。
func normalizeLogLevel(raw string) (zapcore.Level, bool) {
	switch strings.ToLower(strings.TrimSpace(raw)) {
	case "":
		return zapcore.InfoLevel, true
	case "debug":
		return zapcore.DebugLevel, true
	case "info":
		return zapcore.InfoLevel, true
	case "warn":
		return zapcore.WarnLevel, true
	case "error":
		return zapcore.ErrorLevel, true
	default:
		return zapcore.InfoLevel, false
	}
}

// configuredLogLevel 返回实际生效的级别；非法值回落到 defaultLogLevel。
// 第二个返回值是非法原始值（合法时为空），调用方负责写一条 warn。
func configuredLogLevel(raw string) (zapcore.Level, string) {
	level, ok := normalizeLogLevel(raw)
	if !ok {
		return zapcore.InfoLevel, strings.TrimSpace(raw)
	}
	return level, ""
}

// logLevelWouldChange 判断两份级别配置是否等价（用于启动阶段决定要不要
// 按持久化设置重建 logger）。非法值一律视为「有变化」，这样写错的设置会
// 走一次重建并留下 warn，而不是被静默忽略。
func logLevelWouldChange(before, after string) bool {
	beforeLevel, beforeOK := normalizeLogLevel(before)
	afterLevel, afterOK := normalizeLogLevel(after)
	if !beforeOK || !afterOK {
		return !strings.EqualFold(strings.TrimSpace(before), strings.TrimSpace(after))
	}
	return beforeLevel != afterLevel
}

func logFilePaths(cfg *config.Config) (string, string, string) {
	out := strings.TrimSpace(cfg.Logging.OutputPath)
	if strings.EqualFold(out, "stdout") || strings.EqualFold(out, "stderr") {
		return "", "", ""
	}
	if out == "" {
		out = filepath.Join(cfg.App.DataDir, "logs")
	}
	if ext := filepath.Ext(out); ext != "" {
		base := strings.TrimSuffix(out, ext)
		return out, base + ".warn" + ext, base + ".error" + ext
	}
	return filepath.Join(out, "app.log"), filepath.Join(out, "warn.log"), filepath.Join(out, "error.log")
}

// newEmbyCompatLogger 构建只写入 Emby 兼容日志文件的独立 Zap 实例。
// 它不参与 app.log 的日志级别过滤，始终记录 INFO 及以上，确保成功请求也能
// 用于还原客户端的接口调用顺序；轮转参数沿用 logging 配置。
func newEmbyCompatLogger(cfg *config.Config) (*zap.Logger, func(), error) {
	encoderCfg := zap.NewProductionEncoderConfig()
	encoderCfg.EncodeTime = zapcore.ISO8601TimeEncoder
	var encoder zapcore.Encoder
	if strings.EqualFold(strings.TrimSpace(cfg.Logging.Format), "console") {
		encoder = zapcore.NewConsoleEncoder(encoderCfg)
	} else {
		encoder = zapcore.NewJSONEncoder(encoderCfg)
	}

	writer, err := newRotatingFileWriter(embyCompatLogPath(cfg), cfg.Logging)
	if err != nil {
		return nil, nil, err
	}
	log := zap.New(
		zapcore.NewCore(encoder, writer, zap.InfoLevel),
		zap.AddCaller(),
		zap.AddStacktrace(zapcore.ErrorLevel),
		zap.ErrorOutput(zapcore.Lock(os.Stderr)),
	)
	return log, func() { _ = writer.Close() }, nil
}

func embyCompatLogPath(cfg *config.Config) string {
	out := strings.TrimSpace(cfg.Logging.OutputPath)
	if out == "" || strings.EqualFold(out, "stdout") || strings.EqualFold(out, "stderr") {
		return filepath.Join(cfg.App.DataDir, "logs", "emby-compat.log")
	}
	if ext := filepath.Ext(out); ext != "" {
		base := strings.TrimSuffix(out, ext)
		return base + ".emby-compat" + ext
	}
	return filepath.Join(out, "emby-compat.log")
}
