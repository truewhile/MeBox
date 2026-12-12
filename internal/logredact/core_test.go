package logredact

import (
	"bytes"
	"errors"
	"fmt"
	"strings"
	"testing"

	"go.uber.org/zap"
	"go.uber.org/zap/zapcore"
)

// newTestLogger 用和 cmd/server 完全一样的接线方式建 logger：
// 同一个 Encoder + zapcore.NewCore + Option()，保证测的是真实出口。
func newTestLogger(buf *bytes.Buffer, format string) *zap.Logger {
	cfg := zap.NewProductionEncoderConfig()
	cfg.EncodeTime = zapcore.ISO8601TimeEncoder
	var encoder zapcore.Encoder
	if format == "console" {
		encoder = zapcore.NewConsoleEncoder(cfg)
	} else {
		encoder = zapcore.NewJSONEncoder(cfg)
	}
	core := zapcore.NewCore(encoder, zapcore.AddSync(buf), zap.DebugLevel)
	return zap.New(core, Option(), zap.AddCaller())
}

// 出口验证：zap.Error 带 query 的错误文本必须已脱敏，其它字段保持可排查。
func TestOptionRedactsErrorField(t *testing.T) {
	for _, format := range []string{"json", "console"} {
		t.Run(format, func(t *testing.T) {
			var buf bytes.Buffer
			log := newTestLogger(&buf, format)

			err := fmt.Errorf(`fetch tmdb details 254750: Get "https://api.tmdb.org/3/tv/254750?api_key=deadbeefdeadbeefdeadbeefdeadbeef&append_to_response=credits": %w`, errors.New("context deadline exceeded"))
			log.Warn("补采媒体演职员失败",
				zap.String("media_id", "abc"),
				zap.Int("tmdb_id", 254750),
				zap.String("media_type", "tv"),
				zap.Error(err))

			out := buf.String()
			if strings.Contains(out, "deadbeefdeadbeefdeadbeefdeadbeef") {
				t.Fatalf("出口未脱敏: %s", out)
			}
			for _, keep := range []string{"254750", "append_to_response=credits", "补采媒体演职员失败", "context deadline exceeded"} {
				if !strings.Contains(out, keep) {
					t.Fatalf("排查信息 %q 丢失: %s", keep, out)
				}
			}
		})
	}
}

// zap.String 里的 URL（例如直接打 source/候选地址）同样要被覆盖。
func TestOptionRedactsStringFields(t *testing.T) {
	var buf bytes.Buffer
	log := newTestLogger(&buf, "json")
	log.Info("scrape", zap.String("source", "https://img.example/p.jpg?api_key=abcdef0123456789&w=300"))

	out := buf.String()
	if strings.Contains(out, "abcdef0123456789") {
		t.Fatalf("string 字段未脱敏: %s", out)
	}
	if !strings.Contains(out, "w=300") {
		t.Fatalf("非敏感参数丢失: %s", out)
	}
}

// With 附带的常驻字段走的是另一条路径（直接进内层 core），必须一起脱敏。
func TestOptionRedactsWithFields(t *testing.T) {
	var buf bytes.Buffer
	log := newTestLogger(&buf, "json").With(zap.String("upstream", "https://x/y?token=with-secret&a=1"))
	log.Info("hello")

	out := buf.String()
	if strings.Contains(out, "with-secret") {
		t.Fatalf("With 字段未脱敏: %s", out)
	}
	if !strings.Contains(out, "a=1") {
		t.Fatalf("With 字段非敏感参数丢失: %s", out)
	}
}

// 不含敏感内容的日志必须一字不改（避免脱敏层影响正常排查/测试断言）。
func TestOptionLeavesCleanLogsUntouched(t *testing.T) {
	var buf bytes.Buffer
	log := newTestLogger(&buf, "json")
	log.Info("scan finished", zap.String("root", "/media/tv"), zap.Int("files", 42))

	out := buf.String()
	for _, keep := range []string{`"root":"/media/tv"`, `"files":42`, "scan finished"} {
		if !strings.Contains(out, keep) {
			t.Fatalf("%q 被改动: %s", keep, out)
		}
	}
}

// 回归：脱敏层必须包在「每个子 core」上。如果包在 NewTee 外层，
// Tee.Write 会给所有子 core 都写，warn/error 专用文件就会收到低级别日志。
// 这个用例复刻 cmd/server 的接线方式，断言按级别拆分的路由没变。
func TestWrappedTeeKeepsLevelRouting(t *testing.T) {
	var app, warn, errOut bytes.Buffer
	cfg := zap.NewProductionEncoderConfig()
	cfg.EncodeTime = zapcore.ISO8601TimeEncoder
	newCore := func(buf *bytes.Buffer, enabled zapcore.LevelEnabler) zapcore.Core {
		return WrapCore(zapcore.NewCore(zapcore.NewJSONEncoder(cfg), zapcore.AddSync(buf), enabled))
	}
	log := zap.New(zapcore.NewTee(
		newCore(&app, zap.DebugLevel),
		newCore(&warn, zap.LevelEnablerFunc(func(lvl zapcore.Level) bool { return lvl == zapcore.WarnLevel })),
		newCore(&errOut, zap.LevelEnablerFunc(func(lvl zapcore.Level) bool { return lvl >= zapcore.ErrorLevel })),
	))

	log.Info("info line", zap.String("u", "https://x/?api_key=infosecret"))
	log.Warn("warn line")
	log.Error("error line")

	if strings.Contains(warn.String(), "info line") || strings.Contains(errOut.String(), "info line") {
		t.Fatalf("级别路由被破坏: warn=%q err=%q", warn.String(), errOut.String())
	}
	if strings.Contains(errOut.String(), "warn line") {
		t.Fatalf("warn 级串进 error 文件: %q", errOut.String())
	}
	if !strings.Contains(warn.String(), "warn line") || !strings.Contains(errOut.String(), "error line") {
		t.Fatalf("应有的级别丢了: warn=%q err=%q", warn.String(), errOut.String())
	}
	if strings.Contains(app.String(), "infosecret") {
		t.Fatalf("app 文件未脱敏: %s", app.String())
	}
}

func TestFingerprint(t *testing.T) {
	a := Fingerprint("key-one")
	b := Fingerprint("key-one")
	c := Fingerprint("key-two")

	if a != b {
		t.Fatal("同一输入指纹不稳定")
	}
	if a == c {
		t.Fatal("不同输入指纹相同")
	}
	if len(a) != 8 {
		t.Fatalf("指纹长度应为 8，实际 %d (%s)", len(a), a)
	}
	if strings.ContainsAny(a, "0123456789abcdef") == false {
		t.Fatalf("指纹不是十六进制: %s", a)
	}
}
