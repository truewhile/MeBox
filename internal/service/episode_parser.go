// Package service — episode parser for TV series.
//
// Detects season + episode numbers from filenames. Recognised patterns:
//
//	S01E02        / s1e2
//	1x02          / 01x02
//	EP02 / E02
//	第2集         / 第02集
//	[01]          / [001]（字幕组方括号集号，如 [UHA-WINGS][…][01][BDRIP]）
//	番名 01       / 番名 11（标题 + 分隔符 + 集号，要求标题与所在文件夹对得上）
//
// The "1x02" pattern only matches when it is not embedded in a larger number,
// so pixel dimensions such as 1920x1080 / 3840x2160 are never mistaken for
// season×episode (the old pattern read those as S20E108 / S40E216).
//
// For bare episode markers such as "EP02", the parser also looks at parent
// folders like "Season 02" / "S02" / "第2季" before falling back to season 1.
//
// When neither a season nor an episode marker is present, returns (0, 0).
package service

import (
	"fmt"
	"path/filepath"
	"regexp"
	"strconv"
	"strings"
	"unicode"
	"unicode/utf8"
)

var (
	patSEnE = regexp.MustCompile(`(?i)s(\d{1,2})e(\d{1,3})`)
	// patSEnEFraction 捕获 S01E11.5 这类「半集」写法的小数位：只在 SxxEyy 后
	// 紧跟一个点加一位数字时成立；解析时还要确认该数字后面不是另一个数字，
	// 否则 S01E11.1080p 的分辨率会被误读成小数集号。
	patSEnEFraction = regexp.MustCompile(`(?i)s(\d{1,2})e(\d{1,3})\.(\d)`)
	patSEnERange    = regexp.MustCompile(`(?i)s(\d{1,2})e(\d{1,3})\s*[-~–—]\s*(?:s(\d{1,2}))?e?(\d{1,3})(?:[^0-9]|$)`)
	patDanglingSE   = regexp.MustCompile(`(?i)(?:^|[\s._-])s\d{1,2}e(?:[\s._-]|$)`)
	// patNxE 匹配 1x02 这类季集写法的捕获组，同时用于从标题里剔除季集残留
	// （ReplaceAllString），因此本身不带边界守卫。解析时改用 patNxEGuarded，
	// 避免 "1920x1080" 被从中间匹配出 "20x108" 而误判成 S20E108。
	patNxE        = regexp.MustCompile(`(\d{1,2})x(\d{1,3})`)
	patNxEGuarded = regexp.MustCompile(`(?:^|[^0-9])(\d{1,2})x(\d{1,3})(?:[^0-9]|$)`)
	// patBracketEpisode 匹配字幕组常见的纯数字方括号集号，如 [01] / [012]。
	// 限定 1-3 位，避免把 [2024] 这类年份当成集号；含字母的 [NCOP]/[1080p]
	// 自然不匹配。
	patBracketEpisode    = regexp.MustCompile(`\[0*(\d{1,3})\]`)
	patEP                = regexp.MustCompile(`(?i)(?:^|[^a-z])(?:e|ep)\.?\s*(\d{1,3})(?:[^0-9]|$)`)
	patSpecialEpisode    = regexp.MustCompile(`(?i)(?:^|[^a-z0-9])(?:ova|oad|ovd|ona|sp|special(?:[\s._-]*episode)?|extra|bonus|omake)[\s._-]*0*(\d{1,3})(?:[^0-9]|$)`)
	patCN                = regexp.MustCompile(`第\s*([0-9一二三四五六七八九十百零两]+)\s*[集话話期]`)
	patCNRange           = regexp.MustCompile(`第\s*([0-9一二三四五六七八九十百零两]+)\s*[-~–—]\s*([0-9一二三四五六七八九十百零两]+)\s*[集话話期]`)
	patDashEpisode       = regexp.MustCompile(`[\s._-][-–—]\s*(\d{1,3})(?:\s*(?:v\d+)?)?(?:\s*[\[\(._-]|$)`)
	patSeasonFolder      = regexp.MustCompile(`(?i)(?:^|[^a-z])(?:s|season)\.?\s*(\d{1,2})(?:[^0-9]|$)|第\s*([0-9一二三四五六七八九十百零两]+)\s*季`)
	patSeasonOnly        = regexp.MustCompile(`(?i)(?:^|[\s._-])(?:s|season)\.?\s*\d{1,2}(?:[\s._-]|$)`)
	patBareEpisode       = regexp.MustCompile(`^(?:第\s*)?0?(\d{1,3})(?:\s*(?:v\d+)?)?$`)
	patSpecialSeason     = regexp.MustCompile(`(?i)^(?:s0+|season[\s._-]*0+|special[\s._-]*episodes?|specials?|sp|ovas?|oads?|ovds?|onas?|extras?|bonus(?:es)?|omake|picture[\s._-]*drama|ncop|nced|番外篇?|特别篇|特別篇|特典|外传|外傳|总集篇|總集篇|画像特典)$`)
	patSeasonEpisodeZero = regexp.MustCompile(`(?i)s0*([1-9]\d?)e0+(?:[^0-9]|$)`)
	// patCNSeason 匹配中文季/部标记，支持阿拉伯数字与中文数字（如「第二季」「第2部」）。
	patCNSeason = regexp.MustCompile(`第\s*[0-9一二三四五六七八九十百零两]+\s*[季部]`)
	// patResolutionDims 匹配 1920x1080 / 3840×2160 这类像素尺寸。
	patResolutionDims = regexp.MustCompile(`(?i)(\d{3,4})\s*[x×]\s*(\d{3,4})`)
	// patTrailingEpisode 匹配「番名 + 分隔符 + 集号」结尾的写法，如
	// 「拔作岛 01」「某番 11」。番名与集号之间的分隔符可以是空格、点、下划线
	// 或短横线；集号只认 1-3 位，避免 4 位年份（Movie 2014）被当成集号。
	patTrailingEpisode = regexp.MustCompile(`^(.*?)[\s._\-·・]+(\d{1,3})$`)
)

// ParseEpisode tries to extract (season, episode) from an arbitrary filename.
// Returns (0, 0) when nothing recognisable is found.
func ParseEpisode(path string) (season, episode int) {
	name := mediaSidecarBase(path)
	if name == "" {
		name = strings.TrimSuffix(filepath.Base(path), filepath.Ext(path))
	}

	if m := patSEnE.FindStringSubmatch(name); len(m) == 3 {
		season = mustAtoi(m[1])
		episode = mustAtoi(m[2])
		return
	}
	if m := patNxEGuarded.FindStringSubmatch(name); len(m) == 3 {
		season = mustAtoi(m[1])
		episode = mustAtoi(m[2])
		return
	}
	if m := patBracketEpisode.FindStringSubmatch(name); len(m) == 2 {
		var found bool
		season, found = seasonFromParents(path)
		if !found {
			season = 1
		}
		episode = mustAtoi(m[1])
		return
	}
	if m := patSpecialEpisode.FindStringSubmatch(name); len(m) >= 2 {
		return 0, mustAtoi(m[1])
	}
	if m := patEP.FindStringSubmatch(name); len(m) >= 2 {
		var found bool
		season, found = seasonFromParents(path)
		if !found {
			season = 1
		}
		episode = mustAtoi(m[1])
		return
	}
	if m := patCN.FindStringSubmatch(name); len(m) >= 2 {
		var found bool
		season, found = seasonFromParents(path)
		if !found {
			season = 1
		}
		episode = mustAtoi(m[1])
		return
	}
	if m := patDashEpisode.FindStringSubmatch(name); len(m) >= 2 {
		var found bool
		season, found = seasonFromParents(path)
		if !found {
			season = 1
		}
		episode = mustAtoi(m[1])
		return
	}
	if trailingSeason, trailingEpisode, ok := trailingEpisodeFromName(name, path); ok {
		return trailingSeason, trailingEpisode
	}
	if parentSeason, found := seasonFromParents(path); found {
		if m := patBareEpisode.FindStringSubmatch(strings.TrimSpace(name)); len(m) >= 2 {
			season = parentSeason
			episode = mustAtoi(m[1])
			return
		}
	}
	return 0, 0
}

// trailingEpisodeFromName 识别「番名 + 分隔符 + 集号」写法（拔作岛 01 / 某番 11）。
//
// 这种写法没有任何显式集号标记，误判代价高（电影名尾巴上的数字会被当成集号），
// 因此设了三道守卫：
//   - 集号至少两位（01-11 皆可，单独一位「Rocky 4」不算），排除片名序号；
//   - 番名部分必须含字母，纯数字文件名（1917 / 300）不算；
//   - 番名必须与所在文件夹同名；若文件位于 Season 02 / OVA 这类季文件夹下，
//     则直接采用该文件夹的季号。
func trailingEpisodeFromName(name, path string) (season, episode int, ok bool) {
	m := patTrailingEpisode.FindStringSubmatch(name)
	if len(m) != 3 {
		return 0, 0, false
	}
	title := strings.TrimSpace(m[1])
	digits := m[2]
	if title == "" || !containsLetter(title) || len(digits) < 2 {
		return 0, 0, false
	}
	episode = mustAtoi(digits)
	if episode <= 0 {
		return 0, 0, false
	}
	if parentSeason, found := seasonFromParents(path); found {
		return parentSeason, episode, true
	}
	if normalizeNameKey(title) != normalizeNameKey(filepath.Base(filepath.Dir(path))) {
		return 0, 0, false
	}
	return 1, episode, true
}

// containsLetter 报告 s 里是否至少有一个字母（含中日韩文字）。
func containsLetter(s string) bool {
	for _, r := range s {
		if unicode.IsLetter(r) {
			return true
		}
	}
	return false
}

// normalizeNameKey 把番名/文件夹名归一成比较用的键：忽略大小写、空白和
// 常见分隔符，让「拔作岛」「拔作岛.」和「拔作岛 01」的番名部分能对上。
func normalizeNameKey(s string) string {
	var b strings.Builder
	for _, r := range strings.ToLower(strings.TrimSpace(s)) {
		if unicode.IsSpace(r) || strings.ContainsRune("._-·・", r) {
			continue
		}
		b.WriteRune(r)
	}
	return b.String()
}

// ParseEpisodeParts 在 ParseEpisode 的基础上返回集号的小数部分：
// S01E11.5 → (1, 11, 0.5)。小数部分用来把「半集」和同季的整集区分开
// （折叠/身份键、排序、网页端显示集号都带上它），解析不出来时为 0。
func ParseEpisodeParts(path string) (season, episode int, fraction float64) {
	name := mediaSidecarBase(path)
	if name == "" {
		name = strings.TrimSuffix(filepath.Base(path), filepath.Ext(path))
	}
	if m := patSEnE.FindStringSubmatch(name); len(m) == 3 {
		return mustAtoi(m[1]), mustAtoi(m[2]), episodeFractionFromName(name)
	}
	season, episode = ParseEpisode(path)
	return season, episode, 0
}

// episodeFractionFromName 从 "S01E11.5" 这类名字里取出小数部分（0.5）。
// 只在 SxxEyy 后紧跟「点 + 一位数字」、且该数字之后不是数字时才成立，
// 否则 S01E11.1080p / S01E05.10bit 会被读成小数集号。
func episodeFractionFromName(name string) float64 {
	lower := strings.ToLower(name)
	m := patSEnEFraction.FindStringSubmatchIndex(lower)
	if len(m) != 8 {
		return 0
	}
	digitsStart, digitsEnd := m[6], m[7]
	if digitsStart < 0 || digitsEnd <= digitsStart {
		return 0
	}
	if digitsEnd < len(lower) && lower[digitsEnd] >= '0' && lower[digitsEnd] <= '9' {
		return 0
	}
	value, err := strconv.ParseFloat("0."+lower[digitsStart:digitsEnd], 64)
	if err != nil || value <= 0 || value >= 1 {
		return 0
	}
	return value
}

// episodeFractionSuffix 把小数部分渲染成身份/显示后缀：0.5 → ".5"，无小数 → ""。
// 折叠键用它拼接，所以没有小数的集（绝大多数）产生的键与历史完全一致。
func episodeFractionSuffix(fraction float64) string {
	if fraction <= 0 || fraction >= 1 {
		return ""
	}
	formatted := strconv.FormatFloat(fraction, 'f', -1, 64)
	if !strings.HasPrefix(formatted, "0.") {
		return ""
	}
	return formatted[1:]
}

// FormatEpisodeNumber 把整数集号与小数部分拼成显示集号：11 → "11"，11.5 → "11.5"。
func FormatEpisodeNumber(episode int, fraction float64) string {
	return strconv.Itoa(episode) + episodeFractionSuffix(fraction)
}

// resolutionEpisodeArtifact returns the bogus (season, episode) pair the legacy
// `(\d{1,2})x(\d{1,3})` pattern would extract from a WxH pixel-dimension token
// in path — e.g. 1920x1080 -> (20, 108), 3840x2160 -> (40, 216). Reports ok=false
// when the name carries no such token.
//
// MeBox used to persist these pairs into sidecar NFOs, so on rescan the NFO
// would inject the wrong identity back even after the parser was fixed.
func resolutionEpisodeArtifact(path string) (season, episode int, ok bool) {
	name := mediaSidecarBase(path)
	if name == "" {
		return 0, 0, false
	}
	dims := patResolutionDims.FindStringSubmatch(name)
	if len(dims) < 3 {
		return 0, 0, false
	}
	m := patNxE.FindStringSubmatch(dims[1] + "x" + dims[2])
	if len(m) != 3 {
		return 0, 0, false
	}
	return mustAtoi(m[1]), mustAtoi(m[2]), true
}

// dropResolutionArtifactEpisodeIdentity clears a season/episode pair (and the
// episode title generated from it) that only exists because a resolution token
// was once mistaken for an SxxExx marker.
func dropResolutionArtifactEpisodeIdentity(meta *LocalMetadata, mediaPath string) {
	if meta == nil {
		return
	}
	season, episode, ok := resolutionEpisodeArtifact(mediaPath)
	if !ok || meta.SeasonNum != season || meta.EpisodeNum != episode {
		return
	}
	// 只有当文件名本身也无法权威地解析出同一季集号时才判定为伪集号。
	// 例如 Show.S20E108.1920x1080.mkv 的 S20E108 是真实标记，必须保留。
	if parsedSeason, parsedEpisode := ParseEpisode(mediaPath); parsedEpisode > 0 &&
		parsedSeason == meta.SeasonNum && parsedEpisode == meta.EpisodeNum {
		return
	}
	meta.SeasonNum = 0
	meta.EpisodeNum = 0
	if isGeneratedEpisodeTitle(meta.EpisodeTitle, episode) {
		meta.EpisodeTitle = ""
	}
}

// isGeneratedEpisodeTitle reports whether title is the default "第 N 集" /
// "Episode N" form auto-written from an episode number rather than a real name.
func isGeneratedEpisodeTitle(title string, episode int) bool {
	title = strings.TrimSpace(title)
	if title == "" || episode <= 0 {
		return false
	}
	for _, candidate := range []string{
		fmt.Sprintf("第 %d 集", episode),
		fmt.Sprintf("第%d集", episode),
		fmt.Sprintf("第 %d 话", episode),
		fmt.Sprintf("第%d话", episode),
		fmt.Sprintf("第 %d 話", episode),
		fmt.Sprintf("第%d話", episode),
		fmt.Sprintf("Episode %d", episode),
		fmt.Sprintf("EP%d", episode),
	} {
		if strings.EqualFold(title, candidate) {
			return true
		}
	}
	return false
}

// onlineEpisodeIdentityFromPath converts the common anime SxxE00 convention
// to provider-style specials. For example, S01E00 becomes S00E01 and S02E00
// becomes S00E02. Normal episodes retain their parsed identity.
func onlineEpisodeIdentityFromPath(path string) (season, episode int) {
	season, episode = ParseEpisode(path)
	if episode != 0 {
		return season, episode
	}
	name := mediaSidecarBase(path)
	if name == "" {
		name = strings.TrimSuffix(filepath.Base(path), filepath.Ext(path))
	}
	if m := patSeasonEpisodeZero.FindStringSubmatch(name); len(m) == 2 {
		specialEpisode := mustAtoi(m[1])
		if specialEpisode > 0 {
			return 0, specialEpisode
		}
	}
	return season, episode
}

// onlineEpisodeFractionFromPath 返回按在线身份规则得到的集号小数部分：
// S01E11.5 → 0.5。只有在线身份未被重映射（SxxE00 特别篇那种改写）时才给出，
// 避免把重映射后的特别篇又带上原季的小数。
func onlineEpisodeFractionFromPath(path string) float64 {
	season, episode, fraction := ParseEpisodeParts(path)
	if fraction <= 0 || episode <= 0 {
		return 0
	}
	onlineSeason, onlineEpisode := onlineEpisodeIdentityFromPath(path)
	if onlineSeason != season || onlineEpisode != episode {
		return 0
	}
	return fraction
}

type episodeRef struct {
	Season  int
	Episode int
}

func episodeRefsFromTitle(path string) []episodeRef {
	name := mediaSidecarBase(path)
	if name == "" {
		name = strings.TrimSuffix(filepath.Base(path), filepath.Ext(path))
	}
	if refs := parseSEpisodeRange(name); len(refs) > 0 {
		return refs
	}
	if refs := parseCNEpisodeRange(name, path); len(refs) > 0 {
		return refs
	}
	season, episode := ParseEpisode(path)
	if episode <= 0 {
		return nil
	}
	if season <= 0 {
		season = 1
	}
	return []episodeRef{{Season: season, Episode: episode}}
}

func parseSEpisodeRange(name string) []episodeRef {
	m := patSEnERange.FindStringSubmatch(name)
	if len(m) < 5 {
		return nil
	}
	season := mustAtoi(m[1])
	endSeason := season
	if m[3] != "" {
		endSeason = mustAtoi(m[3])
	}
	if season <= 0 || endSeason != season {
		return nil
	}
	start := mustAtoi(m[2])
	end := mustAtoi(m[4])
	return buildEpisodeRefRange(season, start, end)
}

func parseCNEpisodeRange(name, path string) []episodeRef {
	m := patCNRange.FindStringSubmatch(name)
	if len(m) < 3 {
		return nil
	}
	season, found := seasonFromParents(path)
	if !found {
		season = 1
	}
	return buildEpisodeRefRange(season, mustAtoi(m[1]), mustAtoi(m[2]))
}

func buildEpisodeRefRange(season, start, end int) []episodeRef {
	if season <= 0 {
		season = 1
	}
	if start <= 0 || end <= 0 || end < start || end-start > 200 {
		return nil
	}
	refs := make([]episodeRef, 0, end-start+1)
	for episode := start; episode <= end; episode++ {
		refs = append(refs, episodeRef{Season: season, Episode: episode})
	}
	return refs
}

func seasonFromParents(path string) (int, bool) {
	dir := filepath.Dir(path)
	for i := 0; i < 4; i++ {
		base := filepath.Base(dir)
		if base == "." || base == string(filepath.Separator) {
			return 0, false
		}
		if season, ok := seasonFromDir(base); ok {
			return season, true
		}
		parent := filepath.Dir(dir)
		if parent == dir {
			return 0, false
		}
		dir = parent
	}
	return 0, false
}

func seasonFromDir(name string) (int, bool) {
	name = strings.TrimSpace(name)
	if name == "" {
		return 0, false
	}
	if patSpecialSeason.MatchString(name) {
		return 0, true
	}
	if m := patSeasonFolder.FindStringSubmatch(name); len(m) >= 3 {
		for _, group := range m[1:] {
			if group != "" {
				return mustAtoi(group), true
			}
		}
	}
	return 0, false
}

func mustAtoi(s string) int {
	s = strings.TrimSpace(s)
	if v, err := strconv.Atoi(s); err == nil {
		return v
	}
	v := parseChineseNumber(s)
	if v > 0 {
		return v
	}
	return v
}

func parseChineseNumber(s string) int {
	s = strings.TrimSpace(s)
	if s == "" {
		return 0
	}
	digit := func(r rune) (int, bool) {
		switch r {
		case '零', '〇':
			return 0, true
		case '一':
			return 1, true
		case '二', '两':
			return 2, true
		case '三':
			return 3, true
		case '四':
			return 4, true
		case '五':
			return 5, true
		case '六':
			return 6, true
		case '七':
			return 7, true
		case '八':
			return 8, true
		case '九':
			return 9, true
		default:
			return 0, false
		}
	}
	if utf8.RuneCountInString(s) == 1 {
		if v, ok := digit([]rune(s)[0]); ok {
			return v
		}
	}
	total := 0
	current := 0
	for _, r := range s {
		switch r {
		case '百':
			if current == 0 {
				current = 1
			}
			total += current * 100
			current = 0
		case '十':
			if current == 0 {
				current = 1
			}
			total += current * 10
			current = 0
		default:
			v, ok := digit(r)
			if !ok {
				return 0
			}
			current = v
		}
	}
	return total + current
}
