package service

import (
	"path/filepath"
	"regexp"
	"strconv"
	"strings"
	"unicode"
)

// yearPattern extracts a 4-digit year (1900-2099).
var yearPattern = regexp.MustCompile(`(?:^|[^\d])(19\d{2}|20\d{2})(?:[^\d]|$)`)

// noiseTokens are stripped before search.
var noiseTokens = []string{
	// 视频规格
	"1080p", "2160p", "4k", "720p", "480p", "uhd", "ds4k", "fhd",
	"bd", "bdrip", "brrip", "dvd", "dvdrip", "hdtv", "pdtv", "webdl",
	"hdrip", "bluray", "blu-ray", "webrip", "web-dl", "web",
	"x264", "x265", "h264", "h265", "h266", "hevc", "avc", "av1", "vvc", "10bit", "8bit", "hi10p", "hi10",
	"hdr", "hdr10", "sdr", "dts", "ddp", "ddp5", "dd5", "dd2", "eac3", "truehd",
	"dovi", "atmos", "aac", "ac3", "flac", "fps", "hlg", "dv",
	"remux", "extended", "uncut", "remastered", "repack", "proper", "internal",
	"limited", "imax", "directors-cut", "directors_cut",
	"hkfree", "yify", "rarbg", "ettv", "fgt", "tgx", "ctrlhd", "ntb", "flux", "qhstudio",

	// 流媒体平台 / 字幕组 / 国家版本（动漫常见）
	// 注意：不要把同时是常见英文单词的标记放进来（如 max / web / judas），
	// 否则 "Mad Max"、"Web Therapy" 这类正常标题会被误删。裸 "WEB" 发布标记
	// 通常位于分辨率之后，由 releaseBoundary 截断规则处理；"WEB-DL" 则由
	// multiWordNoise 单独匹配。
	"netflix", "nf", "amzn", "hulu", "disney", "hbo",
	"linetv", "ourtv", "iqiyi", "youku", "bilibili", "qiyi", "krj",
	"atvp", "appletv", "apple-tv", "tx", "txweb",
	"crunchyroll", "funimation", "anidb", "horriblesubs", "subsplease",
	"erai-raws", "asw", "smcat", "leopard-raws", "ohys-raws", "colortv",
	"mweb", "ubweb", "hhweb", "adweb", "chdweb", "kurosawa", "qhstudio",

	// 中文字幕标记
	"zm", "zw", "ch", "chs", "cht", "cn", "tc", "sc",
	"中字", "繁字", "简中", "繁中", "国语", "粤语", "日语",

	// 季数前缀残留 — ParseEpisode 已抽取过
	"season", "264", "265", "aac2", "aac5",
}

var noiseTokenSet = func() map[string]struct{} {
	set := make(map[string]struct{}, len(noiseTokens)+1)
	for _, token := range noiseTokens {
		set[token] = struct{}{}
	}
	set["dl"] = struct{}{}
	return set
}()

var releaseBoundaryTokenSet = map[string]struct{}{
	"1080p": {}, "2160p": {}, "4k": {}, "720p": {}, "480p": {}, "uhd": {}, "fhd": {},
	"bd": {}, "bdrip": {}, "brrip": {}, "dvd": {}, "dvdrip": {}, "hdtv": {}, "pdtv": {},
	"webdl": {}, "hdrip": {}, "bluray": {}, "webrip": {}, "web": {}, "remux": {},
	"x264": {}, "x265": {}, "h264": {}, "h265": {}, "h266": {}, "hevc": {}, "avc": {}, "av1": {}, "vvc": {},
}

// weakReleaseBoundaryTokenSet are release tags that double as plausible title
// words. Before any release signal has been seen they are kept as part of the
// title ("Mad Max", "Web Therapy"), so a title is never truncated to nothing;
// after a real signal they behave like any other tag.
var weakReleaseBoundaryTokenSet = map[string]struct{}{
	"bd": {}, "dvd": {}, "web": {},
}

// releaseSignalToken marks the position of an extracted year. The year itself
// is not a title token, but its presence still proves the following tokens are
// release tags ("复仇者联盟4.2019.BD.1080p" must drop "BD"). A control rune is
// used so it can never collide with a real filename token.
const releaseSignalToken = "\u0001"

var dynamicReleaseBoundaryTokenRE = regexp.MustCompile(`(?i)^(?:\d{3,4}p|\d{2,3}fps)$`)

// bracketedTag matches "[anything]", "(anything)" or "{anything}" segments.
var bracketedTag = regexp.MustCompile(`[\[\(\{][^\]\)\}]*[\]\)\}]`)
var multiWordNoise = []*regexp.Regexp{
	regexp.MustCompile(`(?i)\bweb[\s._-]*dl\b`),
	regexp.MustCompile(`(?i)\bblu[\s._-]*ray\b`),
	regexp.MustCompile(`(?i)\bdirectors[\s._-]*cut\b`),
	regexp.MustCompile(`(?i)\berai[\s._-]*raws\b`),
	regexp.MustCompile(`(?i)\bohys[\s._-]*raws\b`),
}

// CleanQuery converts a filename like "Inception.2010.1080p.BluRay.x264.mkv"
// into a TMDb-friendly title plus an optional year hint.
func CleanQuery(raw string) (title string, year int) {
	base := pathBaseSlash(raw)
	if base == "" {
		base = strings.TrimSpace(raw)
	}
	name := strings.TrimSuffix(base, filepath.Ext(base))
	// .strm 可能保留视频扩展名（name.mkv.strm），再剥一层真实视频扩展，
	// 避免「竞女01.mkv」与「竞女01.mp4」被当成不同标题。
	name = mediaFileStem(base)
	if name == "" {
		name = strings.TrimSuffix(base, filepath.Ext(base))
	}
	lower := strings.ToLower(name)

	if m := yearPattern.FindStringSubmatch(lower); len(m) >= 2 {
		if v, err := strconv.Atoi(m[1]); err == nil {
			year = v
			// Keep a positional marker: the year is not a title token, but its
			// presence arms release-tag truncation for what follows.
			lower = strings.ReplaceAll(lower, m[1], " "+releaseSignalToken+" ")
		}
	}

	lower = bracketedTag.ReplaceAllString(lower, " ")

	lower = patSEnE.ReplaceAllString(lower, " ")
	lower = patDanglingSE.ReplaceAllString(lower, " ")
	lower = patNxE.ReplaceAllString(lower, " ")
	lower = patEP.ReplaceAllString(lower, " ")
	lower = patCN.ReplaceAllString(lower, " ")
	// 去掉中文季/部标记（如「第二季」「第2部」），避免残留在标题里既污染
	// 搜索查询又导致整理后的目录名重复季信息。
	lower = patSeasonOnly.ReplaceAllString(lower, " ")
	lower = patCNSeason.ReplaceAllString(lower, " ")

	for _, pat := range multiWordNoise {
		lower = pat.ReplaceAllString(lower, " ")
	}
	for _, sep := range []string{".", "_", "-", "[", "]", "(", ")", "×"} {
		lower = strings.ReplaceAll(lower, sep, " ")
	}
	// 拆分后丢掉过短（≤1）且全为 ASCII 数字 / 字母的"碎片"，避免
	// 「2」「0」「v」之类残留干扰 TMDb 搜索。中文字符不算碎片。
	//
	// seenReleaseBoundary 只有在遇到分辨率/编码等强标记后才置位，置位后其余
	// ASCII 词一律视为发布尾巴丢弃；releaseSignalled 则宽松得多，年份标记也会
	// 置位，它只用来武装弱标记（bd/dvd/web）。这样 "Web Therapy" 不会被截空，
	// 而 "2019.Avatar.1080p" 这种年份前置的标题也不会因为年份标记把后面的
	// 真实标题词当成尾巴丢掉。
	out := make([]string, 0, 8)
	seenReleaseBoundary := false
	releaseSignalled := false
	for _, w := range strings.Fields(lower) {
		if w == releaseSignalToken {
			releaseSignalled = true
			continue
		}
		if dynamicReleaseBoundaryTokenRE.MatchString(w) {
			releaseSignalled = true
			seenReleaseBoundary = true
			continue
		}
		if _, boundary := releaseBoundaryTokenSet[w]; boundary {
			if _, weak := weakReleaseBoundaryTokenSet[w]; weak && !releaseSignalled {
				// Ambiguous tag that is also a plausible title word; keep it
				// until a real release signal proves we are past the title.
			} else {
				releaseSignalled = true
				seenReleaseBoundary = true
				continue
			}
		} else if _, ok := noiseTokenSet[w]; ok {
			continue
		}
		if seenReleaseBoundary && isASCIIWord(w) {
			continue
		}
		if len(w) <= 1 {
			r := []rune(w)
			if len(r) == 1 && r[0] < 128 {
				continue
			}
		}
		out = append(out, w)
	}
	title = strings.TrimSpace(strings.Join(restoreQueryTokenCase(name, out), " "))
	return title, year
}

// queryTokenSeparators mirrors the separator split used while tokenising a
// cleaned filename.
var queryTokenSeparators = []string{".", "_", "-", "[", "]", "(", ")", "×"}

// restoreQueryTokenCase maps the surviving lowercase tokens of a cleaned
// filename back onto the spelling used in the original name.
//
// Tokenisation itself stays case-insensitive: the release-tag rules in this file
// rely on lowercased tokens (and patEP's [^a-z] boundary would misfire on
// "SE7EN"-style names if it ran on mixed case). Rebuilding the display title from
// the original tokens afterwards keeps "The.Matrix.1999.1080p..." as "The Matrix"
// instead of overwriting the user's media with a lowercased title — the lowercased
// form also used to poison metadata lookups. Tokens with no original counterpart
// (fragments produced by a removal) fall back to their lowercase form.
func restoreQueryTokenCase(name string, tokens []string) []string {
	if len(tokens) == 0 {
		return tokens
	}
	originalByLower := make(map[string]string, len(tokens))
	normalized := bracketedTag.ReplaceAllString(name, " ")
	for _, sep := range queryTokenSeparators {
		normalized = strings.ReplaceAll(normalized, sep, " ")
	}
	for _, token := range strings.Fields(normalized) {
		key := strings.ToLower(token)
		if key == "" || key == releaseSignalToken {
			continue
		}
		if _, exists := originalByLower[key]; !exists {
			originalByLower[key] = token
		}
	}
	cased := make([]string, 0, len(tokens))
	for _, token := range tokens {
		if original, ok := originalByLower[token]; ok {
			cased = append(cased, original)
			continue
		}
		cased = append(cased, token)
	}
	return cased
}

func isASCIIWord(s string) bool {
	if s == "" {
		return false
	}
	for _, r := range s {
		if r >= 128 {
			return false
		}
		if (r >= 'a' && r <= 'z') || (r >= '0' && r <= '9') {
			continue
		}
		return false
	}
	return true
}

// versionTitleDropPatterns 是版本身份清洗时「整体去掉」的发布标记：清晰度、
// 帧率、编码、音轨声道。整体匹配而不是靠 token 过滤，是为了不让 "DDP5.1"、
// "H.265" 这类标记在拆词后留下 "5"、"1"、"265" 的碎片数字——碎片会让同一部
// 片的两种压制算出不同标题。
var versionTitleDropPatterns = []*regexp.Regexp{
	regexp.MustCompile(`(?i)\b\d{3,4}[pi]\b`),
	regexp.MustCompile(`(?i)\b\d{3,4}[x×]\d{3,4}\b`),
	regexp.MustCompile(`(?i)\b[48]k\b`),
	regexp.MustCompile(`(?i)\b\d{2,3}fps\b`),
	regexp.MustCompile(`(?i)\b(?:h|x)\.?26[45]\b`),
	regexp.MustCompile(`(?i)\b(?:hevc|avc|av1|vvc|avs)\b`),
	regexp.MustCompile(`(?i)\bddp?\+?\d(?:\.\d)?\b`),
	regexp.MustCompile(`(?i)\b(?:aac|ac3|eac3|dts|truehd|atmos|flac|opus|lpcm)\d?(?:\.\d)?\b`),
	regexp.MustCompile(`(?i)\b\d{1,2}bits?\b`),
	regexp.MustCompile(`(?i)\b(?:v|ver|version)\.?\d+\b`),
}

// versionTitleTokenDropPatterns 是 token 级别的集号 / 季号残留。
// 刻意不含 patEP（"e" 后面直接跟数字）与 patNxE（"20x108" 会命中
// "1920x1080"）：两者会把普通标题里的数字吃掉，正是本函数要避免的问题。
var versionTitleTokenDropPatterns = []*regexp.Regexp{
	regexp.MustCompile(`(?i)^\d{1,2}x\d{1,3}$`),
	regexp.MustCompile(`(?i)^(?:e|ep)\.?\d{1,3}$`),
	regexp.MustCompile(`(?i)^s\d{1,2}$`),
	regexp.MustCompile(`(?i)^\d{2,4}[pi]$`),
}

// versionTitleNoiseTokens 是字幕 / 字幕组标记：同一部片的简繁字幕版本
// 必须折叠成一张卡，所以这些词要从版本身份里去掉。
var versionTitleNoiseTokens = []string{
	"字幕", "字幕组", "字幕社", "字幕組", "中文字幕", "中字字幕", "中英字幕", "中英双字",
	"中英雙字", "双语字幕", "雙語字幕", "外挂字幕", "外掛字幕", "内嵌字幕", "內嵌字幕",
	"简繁字幕", "簡繁字幕", "简繁", "簡繁", "简体", "簡體", "繁体", "繁體",
	"sub", "subs", "subtitle", "subtitles", "hardsub", "softsub", "engsub", "chssub", "chtsub",
}

var versionTitleNoiseSet = func() map[string]struct{} {
	set := make(map[string]struct{}, len(versionTitleNoiseTokens))
	for _, token := range versionTitleNoiseTokens {
		set[token] = struct{}{}
	}
	return set
}()

// versionTitleSeparators 是版本身份清洗时当作分隔符的标点。括号只当分隔符、
// 不删内容：编号常写在括号里（「[UHA-WINGS][01]」「某片 (2)」），删掉内容
// 等于把不同作品又合并成一部。
var versionTitleSeparators = []string{
	".", "_", "-", "+", "&", "@", "#", "~", "!", "?", ",", ":", ";", "'", "\"", "|", "/", "\\",
	"×", "＋", "・", "·", "—", "–", "～", "〜",
	"[", "]", "(", ")", "{", "}", "【", "】", "（", "）", "「", "」", "『", "』",
	"《", "》", "〈", "〉", "〔", "〕", "［", "］", "！", "？", "、", "。", "，", "：", "；",
	"　",
}

// versionTitleNumberRE 抽取标题里的编号 token，供版本身份的标题兜底使用。
var versionTitleNumberRE = regexp.MustCompile(`\d+`)

// CleanVersionTitle 是版本身份专用的标题清洗：只去噪、不丢数字。
//
// 不能直接复用 CleanQuery：它面向 TMDb 搜索，会把长度 ≤1 的 ASCII token 当
// 碎片丢掉（「2」「v」之类）。那条规则一旦用在版本身份上，标题尾部编号就会
// 被吃掉——「某系列作品 1」到「某系列作品 10」全部算成「某系列作品」，十部作品被
// 折成同一张卡。这里保留所有字母数字 token（含单个数字），只去掉标点、空白、
// 字幕标记、清晰度 / 编码标记与压制组后缀；同一部片的多版本（.chs / .cht /
// 1080p / 2160p）因此仍然折叠。
func CleanVersionTitle(raw string) (string, int) {
	base := pathBaseSlash(raw)
	if base == "" {
		return "", 0
	}
	name := trimVersionTitleExtension(base)
	if name == "" {
		return "", 0
	}
	lower := strings.ToLower(name)

	year := 0
	if m := yearPattern.FindStringSubmatch(lower); len(m) >= 2 {
		if v, err := strconv.Atoi(m[1]); err == nil {
			year = v
			lower = strings.ReplaceAll(lower, m[1], " ")
		}
	}

	for _, pat := range versionTitleDropPatterns {
		lower = pat.ReplaceAllString(lower, " "+releaseSignalToken+" ")
	}
	lower = patSEnE.ReplaceAllString(lower, " ")
	lower = patDanglingSE.ReplaceAllString(lower, " ")
	lower = patCN.ReplaceAllString(lower, " ")
	lower = patSeasonOnly.ReplaceAllString(lower, " ")
	lower = patCNSeason.ReplaceAllString(lower, " ")
	// 多词发布标记（WEB-DL / Blu-ray ...）换成发布边界标记，而不是直接删掉：
	// 标记之后的 ASCII 词是压制组尾巴，需要靠这个位置判断该不该保留。
	for _, pat := range multiWordNoise {
		lower = pat.ReplaceAllString(lower, " "+releaseSignalToken+" ")
	}
	for _, sep := range versionTitleSeparators {
		lower = strings.ReplaceAll(lower, sep, " ")
	}

	out := make([]string, 0, 12)
	seenReleaseBoundary := false
	for _, token := range strings.Fields(lower) {
		if token == releaseSignalToken {
			seenReleaseBoundary = true
			continue
		}
		if _, ok := releaseBoundaryTokenSet[token]; ok {
			seenReleaseBoundary = true
			continue
		}
		if dynamicReleaseBoundaryTokenRE.MatchString(token) {
			seenReleaseBoundary = true
			continue
		}
		if versionTitleTokenDropped(token) {
			continue
		}
		// 强发布标记之后的 ASCII 字母 token 是压制组 / 发布尾巴（"x264-GRP"
		// 里的 GRP）。数字仍然保留：编号才是作品身份的一部分。
		if seenReleaseBoundary && isASCIIWord(token) && !isAllDigits(token) {
			continue
		}
		out = append(out, token)
	}
	return strings.Join(out, " "), year
}

// isAllDigits 判断 token 是否全为 ASCII 数字。
func isAllDigits(s string) bool {
	if s == "" {
		return false
	}
	for _, r := range s {
		if r < '0' || r > '9' {
			return false
		}
	}
	return true
}

// versionTitleTokenDropped 判断单个 token 是否属于版本身份噪音。
func versionTitleTokenDropped(token string) bool {
	if token == "" || token == releaseSignalToken {
		return true
	}
	// 纯符号 / 纯标点：拆分隔符之后仍可能留下（如「△」「…」）
	if !strings.ContainsFunc(token, func(r rune) bool {
		return unicode.IsLetter(r) || unicode.IsDigit(r)
	}) {
		return true
	}
	if _, ok := noiseTokenSet[token]; ok {
		return true
	}
	if _, ok := versionTitleNoiseSet[token]; ok {
		return true
	}
	if _, ok := releaseBoundaryTokenSet[token]; ok {
		return true
	}
	if _, ok := videoExtensions["."+token]; ok {
		return true
	}
	for _, pat := range versionTitleTokenDropPatterns {
		if pat.MatchString(token) {
			return true
		}
	}
	// 单个 ASCII 字母（v / x / 版本字母）不是标题内容；单个数字必须保留，
	// 「某系列作品 1」的 1 就是作品身份的一部分。
	if runes := []rune(token); len(runes) == 1 && runes[0] < 128 && !unicode.IsDigit(runes[0]) {
		return true
	}
	return false
}

// trimVersionTitleExtension 只剥真实媒体扩展名（.strm / .mkv / ...）。
// mediaFileStem 会把「1.0」这类标题小数当扩展名去掉，版本身份不能这么干。
func trimVersionTitleExtension(name string) string {
	name = strings.TrimSpace(name)
	if name == "" || name == "." {
		return ""
	}
	ext := filepath.Ext(name)
	lowerExt := strings.ToLower(ext)
	if lowerExt == ".strm" {
		stem := strings.TrimSuffix(name, ext)
		if second := strings.ToLower(filepath.Ext(stem)); second != "" {
			if _, ok := videoExtensions[second]; ok {
				stem = strings.TrimSuffix(stem, filepath.Ext(stem))
			}
		}
		return strings.TrimSpace(stem)
	}
	if _, ok := videoExtensions[lowerExt]; ok {
		return strings.TrimSpace(strings.TrimSuffix(name, ext))
	}
	return name
}
