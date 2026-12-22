package service

import (
	"regexp"
	"strings"
)

const (
	mediaSpecialTheatrical = "theatrical"
	mediaSpecialOVA        = "ova"
	mediaSpecialOAD        = "oad"
	mediaSpecialOVD        = "ovd"
	mediaSpecialONA        = "ona"
	mediaSpecialExtra      = "extra"
	mediaSpecialBonus      = "bonus"
	mediaSpecialOmake      = "omake"
	mediaSpecialPicture    = "picture_drama"
	mediaSpecialNCOP       = "ncop"
	mediaSpecialNCED       = "nced"
	mediaSpecialGeneric    = "special"
)

// mediaSpecialKindHintTokens 覆盖 mediaSpecialKindPatterns 与剧场版判定（patTheatricalTitle /
// pathHasTheatricalFolder）用到的全部字面关键词。
//
// 预筛的意义：mediaSpecialKind 原实现要「按路径分段 × 11 组正则 + 剧场版 2 组正则」，
// 而媒体库路径（例如 saveany/里番合集_已整理/2018年合集/xxx.strm）一个关键词都不含。
// 里番库 4201 行会跑三十多万次正则匹配，pprof 显示占单次列表请求 30% 的 CPU。
// 先做一次大小写归一后的子串检查，不命中直接返回空，命中的才走正则。
var mediaSpecialKindHintTokens = []string{
	"ova", "oad", "ovd", "ona",
	"picture", "画像特典",
	"ncop", "nced",
	"extra", "bonus", "omake",
	"special", "sp", "特别篇", "特別篇", "番外", "特典", "外传", "外傳", "总集篇", "總集篇",
	"剧场版", "劇場版", "动画电影", "動畫電影", "电影版", "電影版", "movie",
}

// mediaSpecialKindMaybeMatches 是 mediaSpecialKind 的快速预筛：整条路径不含任何关键词时，
// 后面的正则一定不会命中。关键词偏宽（例如 "sp"）只会让少数路径多跑一次正则，不影响结果。
func mediaSpecialKindMaybeMatches(lowerPath string) bool {
	for _, token := range mediaSpecialKindHintTokens {
		if strings.Contains(lowerPath, token) {
			return true
		}
	}
	return false
}

var mediaSpecialKindPatterns = []struct {
	kind string
	re   *regexp.Regexp
}{
	{mediaSpecialOVA, regexp.MustCompile(`(?i)(?:^|[^a-z0-9])ova(?:s)?(?:[\s._-]*\d+)?(?:[^a-z0-9]|$)`)},
	{mediaSpecialOAD, regexp.MustCompile(`(?i)(?:^|[^a-z0-9])oad(?:s)?(?:[\s._-]*\d+)?(?:[^a-z0-9]|$)`)},
	{mediaSpecialOVD, regexp.MustCompile(`(?i)(?:^|[^a-z0-9])ovd(?:s)?(?:[\s._-]*\d+)?(?:[^a-z0-9]|$)`)},
	{mediaSpecialONA, regexp.MustCompile(`(?i)(?:^|[^a-z0-9])ona(?:s)?(?:[\s._-]*\d+)?(?:[^a-z0-9]|$)`)},
	{mediaSpecialPicture, regexp.MustCompile(`(?i)(?:^|[^a-z0-9])(?:picture[\s._-]*drama|画像特典)(?:[^a-z0-9]|$)`)},
	{mediaSpecialNCOP, regexp.MustCompile(`(?i)(?:^|[^a-z0-9])ncop(?:\d+)?(?:[^a-z0-9]|$)`)},
	{mediaSpecialNCED, regexp.MustCompile(`(?i)(?:^|[^a-z0-9])nced(?:\d+)?(?:[^a-z0-9]|$)`)},
	{mediaSpecialExtra, regexp.MustCompile(`(?i)(?:^|[^a-z0-9])extras?(?:[\s._-]*\d+)?(?:[^a-z0-9]|$)`)},
	{mediaSpecialBonus, regexp.MustCompile(`(?i)(?:^|[^a-z0-9])bonus(?:es)?(?:[\s._-]*\d+)?(?:[^a-z0-9]|$)`)},
	{mediaSpecialOmake, regexp.MustCompile(`(?i)(?:^|[^a-z0-9])omake(?:[\s._-]*\d+)?(?:[^a-z0-9]|$)`)},
	{mediaSpecialGeneric, regexp.MustCompile(`(?i)(?:^|[^a-z0-9])(?:special(?:[\s._-]*episodes?)?|specials|sps?)(?:[\s._-]*\d+)?(?:[^a-z0-9]|$)|特别篇|特別篇|番外篇?|特典|外传|外傳|总集篇|總集篇`)},
}

func mediaSpecialKind(path string) string {
	// 快筛：不含任何特殊类型关键词的路径直接返回空，省掉「分段 × 11 组正则」的开销。
	if !mediaSpecialKindMaybeMatches(strings.ToLower(path)) {
		return ""
	}
	if pathHasTheatricalFolder(path) || patTheatricalTitle.MatchString(path) {
		return mediaSpecialTheatrical
	}
	for _, part := range strings.FieldsFunc(path, func(r rune) bool {
		return r == '/' || r == '\\'
	}) {
		for _, pattern := range mediaSpecialKindPatterns {
			if pattern.re.MatchString(part) {
				return pattern.kind
			}
		}
	}
	return ""
}
