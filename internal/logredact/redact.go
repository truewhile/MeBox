// Package logredact 是日志/错误文本的密钥脱敏层。
//
// 设计约束（对应「脱敏后还能不能排查」）：
//   - 只打码「值」，键名、其它参数、URL 路径、HTTP 状态码全部保留；
//   - 幂等：把 *** 再喂进来结果不变，所以同一行被套两层也不会变形；
//   - 不解析 URL 再 Encode：保留原始顺序与编码，日志能与抓包/客户端请求逐字比对；
//   - 快速路径：绝大多数日志字段不含敏感词，先做一次小写子串扫描跳过正则。
//
// 该包是叶子包（只依赖标准库与 zap），cmd/server 建 logger 时用它，
// internal/service 的调用点也走它，避免两份实现漂移。
package logredact

import (
	"crypto/sha256"
	"encoding/hex"
	"errors"
	"regexp"
	"strings"
)

// Placeholder 是替换后的固定占位符。保持 ASCII，避免编码/转义差异。
const Placeholder = "***"

// sensitiveKeyPattern 匹配敏感键名。顺序无关（RE2 会对同一位置尝试所有分支），
// 但长键名写在前面可读性更好。
//
// 覆盖：TMDb/Emby/OpenList 的 api_key、OAuth 的 access_token/refresh_token、
// 网盘签名 sign/signature、WebDAV 与网盘的 basic/password、Cookie、AWS 签名族。
const sensitiveKeyPattern = `api[_-]?key|apikey|key|` +
	`access[_-]?token|refresh[_-]?token|id[_-]?token|token|` +
	`password|passwd|pwd|auth|authorization|` +
	`client[_-]?secret|secret|` +
	`signature|sign|sig|` +
	`cookie|session[_-]?id|` +
	`x[_-]?emby[_-]?token|x[_-]?api[_-]?key|` +
	`x[_-]?amz[_-]?signature|x[_-]?amz[_-]?credential|x[_-]?amz[_-]?security[_-]?token|awsaccesskeyid`

var (
	// queryRE 命中 URL query 里的敏感键，保留键名与相邻参数（${1}=分隔符，${2}=键名）。
	queryRE = regexp.MustCompile(`(?i)([?&;])(` + sensitiveKeyPattern + `)=([^&#\s"']*)`)
	// jsonRE 命中 JSON 键值，兼顾 {"access_token":"..."} 与 {"auth_token": "..."}。
	jsonRE = regexp.MustCompile(`(?i)("(?:` + sensitiveKeyPattern + `)"\s*:\s*")((?:[^"\\]|\\.)*)(")`)
	// assignmentRE 命中 k=v / k: v / Authorization: Bearer xxx；
	// 第 2 组保留 Bearer/Basic 之类认证方案，第 3 组才是要打码的值。
	assignmentRE = regexp.MustCompile(`(?im)((?:^|[\s,{;(\[])(?:` + sensitiveKeyPattern + `)\s*[:=]\s*)((?:bearer|basic|digest|token|negotiate)\s+)?([^\s,;"'}\]]+)`)
	// userinfoRE 命中 URL 里的 user:password@，贪婪到 authority 末尾的 @。
	userinfoRE = regexp.MustCompile(`(?i)(://[^/\s:@]+:)([^\s/]+)(@)`)
	// cookieHeaderRE 把 Cookie/Set-Cookie 头的整段值打码（里面是多组 k=v，逐组打码没意义）。
	cookieHeaderRE = regexp.MustCompile(`(?i)(cookie\s*:\s*)([^\r\n]+)`)
)

// secretMarkers 是快速路径的触发词：命中任一才走正则。全部小写。
var secretMarkers = []string{
	"key", "token", "secret", "passw", "pwd", "auth", "cookie",
	"sign", "sig", "session", "credential",
}

// RedactSecrets 对一段可能含密钥的文本做脱敏，返回可直接写日志的文本。
//
// 幂等、对纯文本无副作用：不含敏感键的字符串原样返回（同一指针内容，不做拷贝外的加工）。
func RedactSecrets(s string) string {
	if s == "" || !mayContainSecret(s) {
		return s
	}
	return redactSlow(s)
}

// mayContainSecret 是廉价的绕行判断：没有触发词也没有 userinfo 形态就直接跳过正则。
func mayContainSecret(s string) bool {
	if len(s) < 4 {
		return false
	}
	lower := strings.ToLower(s)
	for _, marker := range secretMarkers {
		if strings.Contains(lower, marker) {
			return true
		}
	}
	// 纯 URL userinfo（https://user:pass@host）可能不含任何触发词。
	return strings.Contains(lower, "://") && strings.Contains(lower, "@")
}

func redactSlow(s string) (out string) {
	out = s
	// 正则全是静态编译产物，理论上不会 panic；这里只作兜底，宁可原样返回也不让日志线程挂掉。
	defer func() {
		if recover() != nil {
			out = s
		}
	}()
	out = cookieHeaderRE.ReplaceAllString(out, `${1}`+Placeholder)
	out = userinfoRE.ReplaceAllString(out, `${1}`+Placeholder+`${3}`)
	out = queryRE.ReplaceAllString(out, `${1}${2}=`+Placeholder)
	out = jsonRE.ReplaceAllString(out, `${1}`+Placeholder+`${3}`)
	return assignmentRE.ReplaceAllString(out, `${1}${2}`+Placeholder)
}

// Fingerprint 返回一个值的短指纹（sha256 前 4 字节，8 位十六进制）。
//
// 用途是「脱敏后排查变难」的补偿：当需要判断两次请求用的是不是同一个 key/token
// （换了 key 还是没换、多实例配的是不是同一份），在 debug 级另加一个 fp 字段即可，
// 既不用把明文写进日志，也能跨日志行对齐。默认不自动加进脱敏结果，
// 避免掩码本身携带任何密钥熵。
func Fingerprint(value string) string {
	sum := sha256.Sum256([]byte(value))
	return hex.EncodeToString(sum[:4])
}

// redactedError 只改 Error() 的文本，保留 Unwrap，errors.Is/As 语义不变。
type redactedError struct {
	err error
}

func (e redactedError) Error() string { return RedactSecrets(e.err.Error()) }

func (e redactedError) Unwrap() error { return e.err }

// RedactError 包一层脱敏错误，供「错误文本要经手别人再落日志」的路径使用。
//
// 注意：日志出口本身已由 WrapCore 统一脱敏，这里只给需要在返回值阶段就脱敏、
// 或错误文本会进 HTTP 响应的调用点用。重复包裹无副作用。
func RedactError(err error) error {
	if err == nil {
		return nil
	}
	var already redactedError
	if errors.As(err, &already) {
		return err
	}
	return redactedError{err: err}
}
