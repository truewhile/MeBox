package reader

import (
	"context"
	"encoding/json"
	"strings"
	"sync"
	"time"

	"github.com/truewhile/MeBox/internal/model"
	"github.com/truewhile/MeBox/internal/service/reader/rule"
)

// 本文件：把书源会话状态（变量 / 登录信息 / 登录请求头 / Cookie）落到 DB。
// 对应 legado 的 CacheManager + CookieStore，按书源 URL 隔离，
// 使登录态在服务端重启后依然有效。

// sourceState 实现 rule.SourceState，按书源 URL 读写 ReaderSourceState。
//
// 落库按字段进行：一次 flush 只写真正变过的列。早期是「整行覆盖」，
// 每个请求带着自己开始时的快照，只要 Cookie 有变化就会把快照里的另外三个
// 字段一起写回——设置页刚保存的源变量会被随后结束的慢请求（章节预取/听书/
// 搜索）用旧快照覆盖掉，表现为「设置生效过，之后又变回默认」。
type sourceState struct {
	svc       *ReaderService
	ctx       context.Context
	sourceURL string
	// 进程内累积区：一次规则执行内可能多次读写，先落内存再统一 flush。
	variable    string
	loginInfo   string
	loginHeader string
	// cookies / cookieMu：domain → "k=v; k=v"。
	// cookieMu 保护这张表：浏览器面板里的多个资源/接口代理请求会并发回写
	// Cookie（见 browser_panel.go），而书源 JS 同时在读，不加锁会 data race。
	cookies  map[string]string
	cookieMu sync.Mutex
	loaded   bool

	toasts   []string
	browsers []rule.BrowserRequest
	// uiRefresh 书源通过 java.reLoginView / refreshExplore / upLoginData
	// 请求重新渲染登录表单（对应 legado 直接操作对话框控件）。
	uiRefresh bool

	// 脏标记按字段分开，flush 只更新标脏的列。
	variableDirty    bool
	loginInfoDirty   bool
	loginHeaderDirty bool
	// cookieDirty 受 cookieMu 保护。cookieGen 在每次 Cookie 变更时自增，
	// flush 写库期间若又有 Cookie 写入（浏览器面板的代理请求是并发的），
	// 写完后不能把新的脏标记一起清掉。
	cookieDirty bool
	cookieGen   uint64
}

// sourceStateFlushTimeout 状态落库超时。写库不跟随请求取消，单独限时。
const sourceStateFlushTimeout = 5 * time.Second

// newSourceState 载入指定书源的会话状态（含解密）。
func (s *ReaderService) newSourceState(ctx context.Context, sourceURL string) *sourceState {
	st := &sourceState{svc: s, ctx: ctx, sourceURL: sourceURL, cookies: map[string]string{}}
	if s.repo == nil || sourceURL == "" {
		st.loaded = true
		return st
	}
	rec, err := s.repo.GetSourceState(ctx, sourceURL)
	if err != nil || rec == nil {
		st.loaded = true
		return st
	}
	st.variable = s.decrypt(rec.Variable)
	st.loginInfo = s.decrypt(rec.LoginInfo)
	st.loginHeader = s.decrypt(rec.LoginHeader)
	if ck := s.decrypt(rec.Cookies); ck != "" {
		_ = json.Unmarshal([]byte(ck), &st.cookies)
	}
	st.loaded = true
	return st
}

func (st *sourceState) GetVariable() string { return st.variable }

func (st *sourceState) SetVariable(v string) {
	if st.variable == v {
		return
	}
	st.variable = v
	st.variableDirty = true
}

// GetVariableKey / SetVariableKey 以键为单位读写源变量 map，
// 对应 legado source.variableMap（规则里的 @get:{} / @put:{} 与 java.get/put 走这里）。
func (st *sourceState) GetVariableKey(key string) string {
	if key == "" {
		return ""
	}
	var m map[string]string
	if json.Unmarshal([]byte(st.variable), &m) != nil {
		return ""
	}
	return m[key]
}

func (st *sourceState) SetVariableKey(key, value string) {
	if key == "" {
		return
	}
	m := map[string]string{}
	_ = json.Unmarshal([]byte(st.variable), &m)
	if m == nil {
		m = map[string]string{}
	}
	m[key] = value
	b, err := json.Marshal(m)
	if err != nil {
		return
	}
	st.SetVariable(string(b))
}

func (st *sourceState) GetLoginInfo() string { return st.loginInfo }

func (st *sourceState) SetLoginInfo(v string) {
	if st.loginInfo == v {
		return
	}
	st.loginInfo = v
	st.loginInfoDirty = true
}

func (st *sourceState) GetLoginHeader() string { return st.loginHeader }

func (st *sourceState) SetLoginHeader(v string) {
	if st.loginHeader == v {
		return
	}
	st.loginHeader = v
	st.loginHeaderDirty = true
}

func (st *sourceState) GetCookie(rawURL string) string { return st.GetCookieKey(rawURL, "") }

func (st *sourceState) GetCookieKey(rawURL, key string) string {
	st.cookieMu.Lock()
	defer st.cookieMu.Unlock()
	return st.getCookieKeyLocked(rawURL, key)
}

// getCookieKeyLocked 的调用方需持有 cookieMu。
func (st *sourceState) getCookieKeyLocked(rawURL, key string) string {
	domain := rule.CookieDomain(rawURL)
	if domain == "" {
		return ""
	}
	raw, ok := st.cookies[domain]
	if !ok {
		return ""
	}
	if key == "" {
		return raw
	}
	return rule.ParseCookie(raw)[key]
}

func (st *sourceState) SetCookie(rawURL, cookie string) {
	domain := rule.CookieDomain(rawURL)
	if domain == "" || strings.TrimSpace(cookie) == "" {
		return
	}
	st.cookieMu.Lock()
	defer st.cookieMu.Unlock()
	merged := rule.MergeCookie(st.cookies[domain], cookie)
	if merged == st.cookies[domain] {
		return
	}
	st.cookies[domain] = merged
	st.cookieDirty = true
	st.cookieGen++
}

func (st *sourceState) RemoveCookie(rawURL string) {
	domain := rule.CookieDomain(rawURL)
	if domain == "" {
		return
	}
	st.cookieMu.Lock()
	defer st.cookieMu.Unlock()
	if _, ok := st.cookies[domain]; !ok {
		return
	}
	delete(st.cookies, domain)
	st.cookieDirty = true
	st.cookieGen++
}

func (st *sourceState) Toast(msg string) { st.toasts = append(st.toasts, msg) }

// RequestUIRefresh 实现 rule.UIState：书源要求重画登录表单。
func (st *sourceState) RequestUIRefresh() { st.uiRefresh = true }

// ApplyLoginData 实现 rule.UIState：把书源给出的值合并进已保存的登录信息。
func (st *sourceState) ApplyLoginData(data map[string]string) {
	if len(data) == 0 {
		return
	}
	cur := map[string]string{}
	if st.loginInfo != "" {
		_ = json.Unmarshal([]byte(st.loginInfo), &cur)
	}
	for k, v := range data {
		cur[k] = v
	}
	if b, err := json.Marshal(cur); err == nil {
		st.SetLoginInfo(string(b))
	}
	st.uiRefresh = true
}

// UIRefreshRequested 返回并清空「重画登录表单」标记。
func (st *sourceState) UIRefreshRequested() bool {
	out := st.uiRefresh
	st.uiRefresh = false
	return out
}

func (st *sourceState) OpenBrowser(url, title string) {
	st.browsers = append(st.browsers, rule.BrowserRequest{URL: url, Title: title})
}

// flush 把累积状态落库（登录信息与 Cookie 加密存储）。
//
// 只写标脏的字段，并且不跟随发起请求的 context：设置页这些操作的结果是在
// 登录请求的尾段保存的，用户点完「完成」马上关面板/切页会让客户端取消请求，
// 用原 ctx 落库会直接失败（只留一条 warn），设置就被静默丢掉。
func (st *sourceState) flush() {
	if st.svc == nil || st.svc.repo == nil || st.sourceURL == "" {
		return
	}
	fields, cookieGen := st.dirtyFields()
	if len(fields) == 0 {
		return
	}
	base := st.ctx
	if base == nil {
		base = context.Background()
	}
	ctx, cancel := context.WithTimeout(context.WithoutCancel(base), sourceStateFlushTimeout)
	defer cancel()

	found, err := st.svc.repo.UpdateSourceStateFields(ctx, st.sourceURL, fields)
	if err == nil && !found {
		// 还没有状态行：用当前快照整行插入。
		err = st.svc.repo.SaveSourceState(ctx, &model.ReaderSourceState{
			SourceURL:   st.sourceURL,
			Variable:    st.variable,
			LoginInfo:   st.svc.encrypt(st.loginInfo),
			LoginHeader: st.svc.encrypt(st.loginHeader),
			Cookies:     st.svc.encrypt(st.cookiesJSON()),
		})
	}
	if err != nil {
		if st.svc.log != nil {
			st.svc.log.Warn("reader: 保存书源会话状态失败: " + err.Error())
		}
		return
	}
	st.clearDirty(cookieGen)
}

// dirtyFields 组装需要落库的字段快照；返回的 cookieGen 用于写成功后判断
// 期间是否有新的 Cookie 变更。
func (st *sourceState) dirtyFields() (map[string]any, uint64) {
	fields := map[string]any{}
	if st.variableDirty {
		fields["variable"] = st.variable
	}
	if st.loginInfoDirty {
		fields["login_info"] = st.svc.encrypt(st.loginInfo)
	}
	if st.loginHeaderDirty {
		fields["login_header"] = st.svc.encrypt(st.loginHeader)
	}
	var cookieGen uint64
	st.cookieMu.Lock()
	if st.cookieDirty {
		fields["cookies"] = st.svc.encrypt(st.cookiesJSONLocked())
		cookieGen = st.cookieGen
	}
	st.cookieMu.Unlock()
	return fields, cookieGen
}

// clearDirty 落库成功后清脏标记；Cookie 在这期间又有变化时保留脏标记，
// 让下一次 flush 再写一次。
func (st *sourceState) clearDirty(cookieGen uint64) {
	st.variableDirty = false
	st.loginInfoDirty = false
	st.loginHeaderDirty = false
	st.cookieMu.Lock()
	if st.cookieGen == cookieGen {
		st.cookieDirty = false
	}
	st.cookieMu.Unlock()
}

// cookiesJSON 返回 Cookie 表的 JSON 串（内部加锁）。
func (st *sourceState) cookiesJSON() string {
	st.cookieMu.Lock()
	defer st.cookieMu.Unlock()
	return st.cookiesJSONLocked()
}

// cookiesJSONLocked 的调用方需持有 cookieMu。
func (st *sourceState) cookiesJSONLocked() string {
	if len(st.cookies) == 0 {
		return ""
	}
	b, err := json.Marshal(st.cookies)
	if err != nil {
		return ""
	}
	return string(b)
}

// snapshotCookies 返回 Cookie 副本（domain → cookie 串）。
func (st *sourceState) snapshotCookies() map[string]string {
	st.cookieMu.Lock()
	defer st.cookieMu.Unlock()
	out := make(map[string]string, len(st.cookies))
	for d, c := range st.cookies {
		out[d] = c
	}
	return out
}

// clearCookies 清空全部 Cookie 并标记待落库（对应 legado removeAllCookies）。
func (st *sourceState) clearCookies() {
	st.cookieMu.Lock()
	defer st.cookieMu.Unlock()
	if len(st.cookies) == 0 {
		return
	}
	st.cookies = map[string]string{}
	st.cookieDirty = true
	st.cookieGen++
}

// CookieForRequest 返回应附加到该请求的 Cookie 串：
// 会话 Cookie 优先，其次是 loginHeader 中显式声明的 Cookie。
func (st *sourceState) CookieForRequest(rawURL string) string {
	if st == nil {
		return ""
	}
	cookie := st.GetCookie(rawURL)
	if h := strings.TrimSpace(st.loginHeader); h != "" {
		var m map[string]any
		if json.Unmarshal([]byte(h), &m) == nil {
			for k, v := range m {
				if strings.EqualFold(k, "cookie") {
					extra := strings.TrimSpace(toStringVal(v))
					if extra != "" {
						cookie = rule.MergeCookie(cookie, extra)
					}
				}
			}
		}
	}
	return cookie
}

// LoginHeaderMap 返回 loginHeader 的解析结果（除 Cookie 外的头）。
func (st *sourceState) LoginHeaderMap() map[string]string {
	out := map[string]string{}
	if st == nil || strings.TrimSpace(st.loginHeader) == "" {
		return out
	}
	var m map[string]any
	if json.Unmarshal([]byte(st.loginHeader), &m) != nil {
		return out
	}
	for k, v := range m {
		out[k] = toStringVal(v)
	}
	return out
}

func toStringVal(v any) string {
	if s, ok := v.(string); ok {
		return s
	}
	b, err := json.Marshal(v)
	if err != nil {
		return ""
	}
	return string(b)
}

// encrypt / decrypt 复用全局 CryptoService（密钥来自 JWTSecret）。
func (s *ReaderService) encrypt(plain string) string {
	if s.crypto == nil {
		return plain
	}
	return s.crypto.Encrypt(plain)
}

func (s *ReaderService) decrypt(value string) string {
	if s.crypto == nil {
		return value
	}
	return s.crypto.Decrypt(value)
}

var _ rule.SourceState = (*sourceState)(nil)
