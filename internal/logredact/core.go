package logredact

import (
	"fmt"

	"go.uber.org/zap"
	"go.uber.org/zap/zapcore"
)

// Option 是要传给 zap.New 的选项，把整个 logger 的每次写日志都过一遍脱敏。
//
// 注意：只能用于「单个 core」的 logger。带 NewTee 的 logger 必须对每个子 core
// 各调一次 WrapCore —— Tee.Write 会把条目写给所有子 core，而级别过滤只发生在
// 各子 core 自己的 Check 里；把本层包在 Tee 外面会让按级别拆分的文件
// （app.log / warn.log / error.log）收到不该有的级别。见 cmd/server/logging.go。
//
// 为什么选 Core 层而不是「每个调用点套 zap.Error(redact(...))」：
//   - 仓库里 zap.Error 有 299 处、zap.String 更多，逐点改必漏且会随新代码回潮；
//   - Core.Write 是所有字段的唯一汇合点（含 zap.Error、zap.String、With 附带的常驻字段），
//     一处生效即覆盖全部现有与将来的调用点；
//   - 不动 Encoder，因此 JSON/console 两种格式、caller、stacktrace 全部照旧。
//
// 它默认开启且没有开关：日志脱敏属于「配错了就泄密」的安全默认，不提供关闭入口。
func Option() zap.Option {
	return zap.WrapCore(WrapCore)
}

// WrapCore 把任意外层 Core 包成脱敏 Core。
func WrapCore(c zapcore.Core) zapcore.Core {
	if c == nil {
		return nil
	}
	return redactCore{Core: c}
}

type redactCore struct {
	zapcore.Core
}

// With 必须自己脱敏：常驻字段直接进内层 core，不会再经过 Write。
func (c redactCore) With(fields []zapcore.Field) zapcore.Core {
	return redactCore{Core: c.Core.With(redactFields(fields))}
}

// Check 按 zap 文档推荐的写法自己 AddCore，保证 Write 落在本层。
//
// 用 Enabled 而不是转调内层 Check：本项目的 core 全是 ioCore / LevelEnablerFunc，
// 没有 sampler（sampler 的 Check 会做采样决策，那种情况下必须改成「探测内层 Check」）。
// 关键约束见 cmd/server/logging.go：本层必须包在「最内层的每个 core」上，
// 不能包在 NewTee 之外——Tee.Write 会把条目写给所有子 core，
// 级别过滤只在各子 core 自己的 Check 里生效，包在外面会让 warn.log 收到 info。
func (c redactCore) Check(entry zapcore.Entry, ce *zapcore.CheckedEntry) *zapcore.CheckedEntry {
	if !c.Enabled(entry.Level) {
		return ce
	}
	return ce.AddCore(entry, c)
}

func (c redactCore) Write(entry zapcore.Entry, fields []zapcore.Field) error {
	return c.Core.Write(entry, redactFields(fields))
}

// redactFields 逐字段脱敏。没有任何改动时返回原切片，避免每条日志都复制。
func redactFields(fields []zapcore.Field) []zapcore.Field {
	var out []zapcore.Field
	for i, field := range fields {
		redacted, changed := redactField(field)
		if !changed {
			continue
		}
		if out == nil {
			out = make([]zapcore.Field, len(fields))
			copy(out, fields)
		}
		out[i] = redacted
	}
	if out == nil {
		return fields
	}
	return out
}

// redactField 把敏感值就地打码。
//
// error 字段统一转成 string 字段：zap 原生编码 error 时还会额外产出 errorVerbose
// （fmt %+v），那条路径绕开本层，会把明文再写一遍，所以这里直接丢掉 verbose，
// 只保留脱敏后的 message —— caller 与 stacktrace 不受影响，定位靠它们。
func redactField(field zapcore.Field) (zapcore.Field, bool) {
	switch field.Type {
	case zapcore.StringType:
		if redacted := RedactSecrets(field.String); redacted != field.String {
			field.String = redacted
			return field, true
		}
	case zapcore.ByteStringType:
		if raw, ok := field.Interface.([]byte); ok {
			if redacted := RedactSecrets(string(raw)); redacted != string(raw) {
				field.Interface = []byte(redacted)
				return field, true
			}
		}
	case zapcore.ErrorType:
		if asError, ok := field.Interface.(error); ok && asError != nil {
			return stringField(field, asError.Error()), true
		}
	case zapcore.StringerType:
		if stringer, ok := field.Interface.(fmt.Stringer); ok && stringer != nil {
			return stringField(field, stringer.String()), true
		}
	case zapcore.ReflectType:
		switch value := field.Interface.(type) {
		case string:
			return stringField(field, value), true
		case []byte:
			return stringField(field, string(value)), true
		case error:
			if value != nil {
				return stringField(field, value.Error()), true
			}
		case fmt.Stringer:
			if value != nil {
				return stringField(field, value.String()), true
			}
		}
	}
	return field, false
}

// stringField 把任意类型的字段降级成脱敏后的 string 字段。
func stringField(field zapcore.Field, value string) zapcore.Field {
	field.Type = zapcore.StringType
	field.String = RedactSecrets(value)
	field.Integer = 0
	field.Interface = nil
	return field
}
