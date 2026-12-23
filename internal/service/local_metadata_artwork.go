package service

import (
	"image"
	_ "image/gif"
	_ "image/jpeg"
	_ "image/png"
	"net/url"
	"os"
	"path/filepath"
	"regexp"
	"strings"
	"sync"
	"time"
)

func metadataFromArtwork(mediaPath, showBaseDir, libraryRoot string) *LocalMetadata {
	meta := &LocalMetadata{}
	mergeArtworkMetadata(meta, mediaPath, showBaseDir, libraryRoot)
	if meta.PosterURL == "" && meta.BackdropURL == "" {
		return nil
	}
	return meta
}

func mergeArtworkMetadata(meta *LocalMetadata, mediaPath, showBaseDir, libraryRoot string) {
	if meta == nil {
		return
	}
	mediaDir := filepath.Dir(mediaPath)
	if localPoster := firstLocalPoster(mediaPath, showBaseDir); localPoster != "" {
		meta.PosterURL = localPoster
	} else if meta.PosterURL == "" && looseArtworkFallbackAllowed(mediaDir, libraryRoot) {
		meta.PosterURL = firstAdultLooseImage(mediaDir, "poster")
	} else if isHTTPish(meta.PosterURL) {
		// 远程候选优先改用本地：远端海报可能早就是死链（实测成人库库 1174 条
		// hembed 地址 HEAD 返 410 Gone），而本地图就躺在同一个目录里。
		// 这条兜底不看作品身份，所以「同一部片被字幕组后缀拆成多条 .strm」的
		// 目录也能救回来；它只在前两档都没取到图、且当前是远程地址时生效，
		// 不会改动本地海报之间的既有优先级。
		if localPoster := firstLocalPortraitPoster(mediaPath, showBaseDir); localPoster != "" {
			meta.PosterURL = localPoster
		}
	}
	dirs := []string{mediaDir, showBaseDir}
	for _, dir := range dirs {
		if dir == "" {
			continue
		}
		if img := firstExistingImage(dir, localBackdropCandidates(mediaPath)...); img != "" {
			meta.BackdropURL = img
			break
		}
		if meta.BackdropURL == "" && looseArtworkFallbackAllowed(dir, libraryRoot) {
			meta.BackdropURL = firstAdultLooseImage(dir, "backdrop")
		}
	}
	if !isLocalPath(meta.PosterURL) {
		if dmmPoster := adultDMMPosterFromSampleURL(meta.BackdropURL); dmmPoster != "" {
			meta.PosterURL = dmmPoster
		}
	}
	if meta.PosterURL != "" || meta.BackdropURL != "" {
		meta.HasArtwork = true
	}
}

// posterCandidateBuilder 去重收集候选名，保持首次出现顺序。
type posterCandidateBuilder struct {
	names []string
	seen  map[string]struct{}
}

func newPosterCandidateBuilder(capacity int) *posterCandidateBuilder {
	return &posterCandidateBuilder{names: make([]string, 0, capacity), seen: map[string]struct{}{}}
}

func (b *posterCandidateBuilder) add(name string) {
	name = strings.TrimSpace(name)
	if name == "" {
		return
	}
	key := strings.ToLower(name)
	if _, ok := b.seen[key]; ok {
		return
	}
	b.seen[key] = struct{}{}
	b.names = append(b.names, name)
}

// localPosterPrimaryCandidates 返回优先级最高的同名海报：<stem>-poster / .poster
// 以及编号命名衍生名。这些是下载工具/刮削器明确命名的"这条片的海报"，
// 横版竖版都算数，调用方用 explicitPosterImage 判定。
func localPosterPrimaryCandidates(mediaPath string) []string {
	b := newPosterCandidateBuilder(16)
	for _, base := range mediaSidecarBaseVariants(mediaPath) {
		b.add(base + "-poster")
		b.add(base + ".poster")
	}
	return append(adultArtworkNameCandidates(mediaPath, "poster"), b.names...)
}

// localPosterGenericCandidates 返回目录级通用海报名。这些名字与具体文件无关，
// 只能靠目录结构推断归属，调用方需限制为「该目录只有一部作品」。
//
// 这里刻意不含 cover：cover.jpg 是音乐库的写法（音乐库用 folder.jpg 为主），
// 实测全库 14167 条里 cover.jpg 命中 0 次，放进电影目录只会把无关的
// "封面截图"当海报。
func localPosterGenericCandidates() []string {
	return []string{"poster", "folder", "movie", "show"}
}

// localPosterLooseCandidates 返回兜底候选：名字能对上这条媒体的图
// （<stem>-cover / <stem>.cover / <stem> / <stem>-thumb / <stem>.thumb）。
// 这些名字带文件名信息，所以算「有识别性」，排在目录级通用海报之后。
//
// 这里刻意不含裸 thumb / 裸 cover：它们只是文件夹里的公共图，不知道属于
// 哪部片，拿来凑数会让无关条目共用同一张横图（实测 419 条 poster 指向
// thumb.jpg，其中 380 条目录里没有任何名字对得上的图）。这种情况应当留空。
func localPosterLooseCandidates(mediaPath string) []string {
	b := newPosterCandidateBuilder(16)
	for _, base := range mediaSidecarBaseVariants(mediaPath) {
		b.add(base + "-cover")
		b.add(base + ".cover")
		b.add(base)
		b.add(base + "-thumb")
		b.add(base + ".thumb")
	}
	return b.names
}

// localPosterCandidates 保留旧的合并视图：优先级从高到低。
func localPosterCandidates(mediaPath string) []string {
	out := localPosterPrimaryCandidates(mediaPath)
	out = append(out, localPosterGenericCandidates()...)
	return append(out, localPosterLooseCandidates(mediaPath)...)
}

func localBackdropCandidates(mediaPath string) []string {
	names := make([]string, 0, 24)
	seen := map[string]struct{}{}
	add := func(name string) {
		name = strings.TrimSpace(name)
		if name == "" {
			return
		}
		key := strings.ToLower(name)
		if _, ok := seen[key]; ok {
			return
		}
		seen[key] = struct{}{}
		names = append(names, name)
	}
	_, episode := ParseEpisode(mediaPath)
	for _, base := range mediaSidecarBaseVariants(mediaPath) {
		// Jellyfin/Emby commonly stores an episode still beside the video as
		// "<episode>-thumb.jpg" or "<episode>.jpg". Episode-specific artwork
		// must win over a series-level fanart.jpg in the parent folder,
		// otherwise a rescan flattens every episode to the same backdrop.
		add(base + "-thumb")
		add(base + ".thumb")
		if episode > 0 {
			add(base + "-still")
			add(base + ".still")
			add(base + "-scene")
			add(base + ".scene")
			add(base)
		}
		add(base + "-fanart")
		add(base + ".fanart")
		add(base + "-backdrop")
		add(base + ".backdrop")
		add(base + "-background")
	}
	for _, name := range []string{"fanart", "backdrop", "background", "landscape", "banner", "clearart"} {
		add(name)
	}
	return append(adultArtworkNameCandidates(mediaPath, "backdrop"), names...)
}

func adultArtworkNameCandidates(mediaPath, kind string) []string {
	code := AdultCodeFromMediaPath(mediaPath)
	if code == "" {
		return nil
	}
	compact := strings.ReplaceAll(code, "-", "")
	bases := []string{code, compact}
	bases = append(bases, adultDMMNameCandidates(code)...)
	out := make([]string, 0, len(bases)*6)
	for _, base := range bases {
		if base == "" {
			continue
		}
		if kind == "poster" {
			out = append(out, base, base+"-poster", base+".poster", base+"-cover", base+".cover", base+"-thumb", base+".thumb", base+"pl", base+"-pl")
		} else {
			out = append(out, base+"-fanart", base+".fanart", base+"-backdrop", base+".backdrop", base+"-background", base+"-landscape", base+"jp", base+"jp-1")
		}
	}
	return out
}

func adultDMMNameCandidates(code string) []string {
	parts := adultStandardPattern.FindStringSubmatch(code)
	if len(parts) < 3 {
		return nil
	}
	prefix := strings.ToLower(parts[1])
	num := strings.TrimLeft(parts[2], "0")
	if num == "" {
		num = "0"
	}
	padded := num
	for len(padded) < 5 {
		padded = "0" + padded
	}
	return []string{prefix + padded}
}

func firstExistingImage(dir string, names ...string) string {
	if dir == "" {
		return ""
	}
	for _, name := range names {
		for _, ext := range []string{".jpg", ".jpeg", ".png", ".webp", ".gif", ".bmp", ".tbn", ".img"} {
			path := filepath.Join(dir, name+ext)
			if fileExists(path) {
				return filepath.Clean(path)
			}
		}
	}
	return ""
}

func nfoPosterValues(doc *nfoDocument) []string {
	if doc == nil {
		return nil
	}
	values := []string{doc.Poster, doc.Art.Poster}
	for _, thumb := range doc.Thumbs {
		aspect := strings.ToLower(strings.TrimSpace(thumb.Aspect))
		if aspect == "" || aspect == "poster" || aspect == "cover" || aspect == "default" {
			values = append(values, thumb.Value)
		}
	}
	values = append(values, doc.Art.Thumb)
	return values
}

func nfoBackdropValues(doc *nfoDocument) []string {
	if doc == nil {
		return nil
	}
	values := []string{doc.Fanart.Value, doc.Art.Fanart, doc.Art.Backdrop, doc.Art.Background, doc.Art.Landscape, doc.Art.Banner}
	for _, thumb := range doc.Thumbs {
		aspect := strings.ToLower(strings.TrimSpace(thumb.Aspect))
		if aspect == "fanart" || aspect == "backdrop" || aspect == "background" || aspect == "landscape" {
			values = append(values, thumb.Value)
		}
	}
	values = append(values, doc.Fanart.Thumbs...)
	return values
}

func firstLocalPoster(mediaPath, showBaseDir string) string {
	mediaDir := filepath.Dir(mediaPath)
	dirs := []string{mediaDir}
	if showBaseDir != "" && !samePath(showBaseDir, mediaDir) {
		dirs = append(dirs, showBaseDir)
	}
	// 1) 同名 poster：显式命名，横版竖版都认。先在媒体目录找，再退到剧根目录
	//    （剧场版/合集会把 <剧名>-poster.jpg 放在上一层）。
	primary := localPosterPrimaryCandidates(mediaPath)
	for _, dir := range dirs {
		if localPoster := firstExistingPosterImage(dir, true, primary...); localPoster != "" {
			return localPoster
		}
	}
	// 2) 目录级通用海报（poster.jpg / folder.jpg）只能靠目录结构推断归属。
	//    媒体目录要放行需同时满足三项（见 genericPosterAllowedInMediaDir）：
	//    这条本身没有集号、目录里只有一部作品、图片是竖版。
	//    剧根目录（showBaseDir）是剧级海报的正常位置，不受这三项限制。
	for _, dir := range dirs {
		if dir == mediaDir && !genericPosterAllowedInMediaDir(mediaPath, mediaDir) {
			continue
		}
		if localPoster := firstExistingPosterImage(dir, false, localPosterGenericCandidates()...); localPoster != "" {
			return localPoster
		}
	}
	// 3) 名字能对上这条媒体的兜底图（<stem>-thumb / <stem>.cover 等）。
	loose := localPosterLooseCandidates(mediaPath)
	for _, dir := range dirs {
		if localPoster := firstExistingPosterImage(dir, true, loose...); localPoster != "" {
			return localPoster
		}
	}
	return ""
}

// genericPosterAllowedInMediaDir 报告媒体目录里的目录级通用海报
// （poster.jpg / folder.jpg）能否算给 mediaPath 这一条。
//
// 非分集条目：目录里只有一部作品才放行。判的是「作品」不是「文件个数」——
// 同一部片的 1080p 与 2160p、cd1 与 cd2 是一个作品两个文件，按文件个数判会
// 把它们误当成「平铺了多部片」，从而丢掉本该采用的 poster.jpg。
//
// 分集条目：一季几十集的目录共用一张整剧海报会把每集摊平（真实库实测），
// 所以只在「这个目录只装了一个视频文件」时放行 —— 成人库/OVA 常见结构就是
// 一部作品一个文件夹、只放一集，这种目录里 poster.jpg 的归属是明确的。
//
// 图片本身另需满足 nonLandscapePosterImage（不是横图，见 firstExistingPosterImage）。
func genericPosterAllowedInMediaDir(mediaPath, mediaDir string) bool {
	if season, episode := ParseEpisode(mediaPath); season > 0 || episode > 0 {
		return countMediaFilesInDir(mediaDir) <= 1
	}
	return countMediaWorksInDir(mediaDir) <= 1
}

// firstLocalPortraitPoster 在媒体目录（再退到剧根）里找一张可用的本地图，供
// 「当前海报是远程地址」时优先改用本地。它**不看作品身份**：只要图片不是横图
// （见 nonLandscapePosterImage）或者名字明确指向这条媒体就收。用来救那些被
// 「作品身份判成多部」卡住的目录 —— 真实案例：同一部片的 .strm 带上字幕组后缀后
// 归一化不相等，countMediaWorksInDir 返回 2，firstLocalPoster 的目录级海报被
// 挡掉，目录里明明躺着一张 poster.jpg 却用不上。
//
// 名字顺序：
//  1. <stem>-poster / <stem>.poster（横竖都收，名字明确指向这条媒体）；
//  2. poster / folder / movie / show（非横图；分集条目只有在目录里只装一个视频
//     文件时才参与媒体目录这一档，否则一季每集都会退化成同一张整剧海报）；
//  3. <stem>-cover / <stem>.cover / <stem> / <stem>-thumb / <stem>.thumb（非横图）。
func firstLocalPortraitPoster(mediaPath, showBaseDir string) string {
	mediaDir := filepath.Dir(mediaPath)
	dirs := []string{mediaDir}
	if showBaseDir != "" && !samePath(showBaseDir, mediaDir) {
		dirs = append(dirs, showBaseDir)
	}
	primary := localPosterPrimaryCandidates(mediaPath)
	for _, dir := range dirs {
		if img := firstExistingPosterImage(dir, true, primary...); img != "" {
			return img
		}
	}
	episodic := false
	if season, episode := ParseEpisode(mediaPath); season > 0 || episode > 0 {
		episodic = true
	}
	// 分集条目只有在「目录里就一个视频」时才允许媒体目录的通用名海报，
	// 否则一季几十集会全部退化成本季剧海报。
	skipMediaDirGeneric := episodic && countMediaFilesInDir(mediaDir) > 1
	generic := localPosterGenericCandidates()
	for _, dir := range dirs {
		if dir == mediaDir && skipMediaDirGeneric {
			continue
		}
		if img := firstExistingPosterImage(dir, false, generic...); img != "" {
			return img
		}
	}
	loose := localPosterLooseCandidates(mediaPath)
	for _, dir := range dirs {
		if img := firstExistingPosterImage(dir, false, loose...); img != "" {
			return img
		}
	}
	return ""
}

// firstExistingPosterImage 在 dir 里按名字顺序找第一张可用海报。
// explicit=true 时用于名字明确指向这条媒体的图（<stem>-poster / <stem>-thumb）：
// 横版也接受，但要求能解码且不是占位小图；
// explicit=false 时用于目录级通用名（poster.jpg / folder.jpg）：不能是横图
// （见 nonLandscapePosterImage），否则横版截图/剧照会被当成海报。
func firstExistingPosterImage(dir string, explicit bool, names ...string) string {
	if dir == "" {
		return ""
	}
	for _, name := range names {
		if isRejectedPosterName(name) {
			continue
		}
		for _, ext := range []string{".jpg", ".jpeg", ".png", ".webp", ".gif", ".bmp", ".tbn", ".img"} {
			path := filepath.Join(dir, name+ext)
			if !fileExists(path) {
				continue
			}
			if explicit {
				if explicitPosterImage(path) {
					return filepath.Clean(path)
				}
				continue
			}
			if nonLandscapePosterImage(path) {
				return filepath.Clean(path)
			}
		}
	}
	return ""
}

// looseArtworkFallbackAllowed reports whether an unmatched image sitting in dir
// can be attributed to mediaPath. Such an image carries no filename relation to
// a specific video, so it is only trustworthy when the folder holds a single
// media file and that folder is not the library root. Download tools routinely
// drop unrelated titles flat into one directory (a 115 cloud-download library,
// for example); claiming the first "*-poster.jpg" there made every item show the
// same artwork. Mirrors the root-level guard findMovieNFO already applies to
// loose NFO files.
func looseArtworkFallbackAllowed(dir, libraryRoot string) bool {
	if dir == "" {
		return false
	}
	if libraryRoot != "" && samePath(dir, libraryRoot) {
		return false
	}
	return countMediaFilesInDir(dir) <= 1
}

// countMediaFilesInDir counts the video files directly inside dir, stopping once
// more than one is found. It walks the real directory rather than reusing the
// loose-image glob because a shared folder may contain no images at all.
var mediaDirCountCache = struct {
	mu    sync.Mutex
	items map[string]mediaDirCountEntry
}{items: make(map[string]mediaDirCountEntry)}

type mediaDirCountEntry struct {
	count     int
	expiresAt time.Time
}

const mediaDirCountTTL = 30 * time.Second

// countMediaFilesInDir 判断平铺目录里是否有多部媒体。结果缓存 30 秒：
// 平铺目录里每个媒体都会调用一次，缓存前是 O(n²) 次 ReadDir。
func countMediaFilesInDir(dir string) int {
	key := filepath.Clean(dir)
	now := time.Now()
	mediaDirCountCache.mu.Lock()
	if entry, ok := mediaDirCountCache.items[key]; ok && now.Before(entry.expiresAt) {
		mediaDirCountCache.mu.Unlock()
		return entry.count
	}
	mediaDirCountCache.mu.Unlock()

	entries, err := os.ReadDir(key)
	count := 0
	if err == nil {
		for _, entry := range entries {
			if entry.IsDir() {
				continue
			}
			if _, ok := videoExtensions[strings.ToLower(filepath.Ext(entry.Name()))]; !ok {
				continue
			}
			count++
			if count > 1 {
				break
			}
		}
	}

	mediaDirCountCache.mu.Lock()
	if len(mediaDirCountCache.items) > 4000 {
		mediaDirCountCache.items = make(map[string]mediaDirCountEntry)
	}
	mediaDirCountCache.items[key] = mediaDirCountEntry{count: count, expiresAt: now.Add(mediaDirCountTTL)}
	mediaDirCountCache.mu.Unlock()
	return count
}

// mediaDirWorksCache 与 mediaDirCountCache 同一套路（30 秒 TTL）。
// 平铺目录里每个媒体都会问一次「这目录里几部作品」，不缓存就是 O(n²) 次 ReadDir。
var mediaDirWorksCache = struct {
	mu    sync.Mutex
	items map[string]mediaDirWorksEntry
}{items: make(map[string]mediaDirWorksEntry)}

type mediaDirWorksEntry struct {
	works     int
	expiresAt time.Time
}

// countMediaWorksInDir 统计 dir 下（不递归）有几部「作品」，找到第 2 部就返回。
//
// 与 countMediaFilesInDir 的区别：同一部片的 1080p / 2160p、cd1 / cd2 是多个
// 文件、一部作品，只算 1。按文件个数判「平铺目录」会把「一部片多个版本」的
// 目录误判成多部片，于是丢掉本该采用的 poster.jpg（真实案例：
// 电影\示例电影 (2026)\ 里 1080p 与 2160p 两个 .strm，
// 结果横版 thumb.jpg 顶替了竖版 poster.jpg）。
func countMediaWorksInDir(dir string) int {
	key := filepath.Clean(dir)
	now := time.Now()
	mediaDirWorksCache.mu.Lock()
	if entry, ok := mediaDirWorksCache.items[key]; ok && now.Before(entry.expiresAt) {
		mediaDirWorksCache.mu.Unlock()
		return entry.works
	}
	mediaDirWorksCache.mu.Unlock()

	entries, err := os.ReadDir(key)
	works := 0
	if err == nil {
		seen := make([]string, 0, 4)
		for _, entry := range entries {
			if entry.IsDir() {
				continue
			}
			stem, ok := mediaFileNameStem(entry.Name())
			if !ok {
				continue
			}
			identity := workIdentityKey(stem)
			if identity == "" {
				// 纯技术名文件（1080p.mkv 之类）归一化后空了，退回文件名本体，
				// 否则一堆这种文件会被并成"一部作品"。
				identity = strings.ToLower(stem)
			}
			duplicate := false
			for _, existing := range seen {
				if sameMediaWork(existing, identity) {
					duplicate = true
					break
				}
			}
			if duplicate {
				continue
			}
			works++
			if works > 1 {
				break
			}
			seen = append(seen, identity)
		}
	}

	mediaDirWorksCache.mu.Lock()
	if len(mediaDirWorksCache.items) > 4000 {
		mediaDirWorksCache.items = make(map[string]mediaDirWorksEntry)
	}
	mediaDirWorksCache.items[key] = mediaDirWorksEntry{works: works, expiresAt: now.Add(mediaDirCountTTL)}
	mediaDirWorksCache.mu.Unlock()
	return works
}

// mediaFileNameStem 返回媒体文件名去扩展名的部分；保留下载扩展名的写法
// （竞女01.mkv.strm）会再剥一层视频扩展，否则 "mkv" 会混进作品身份键。
// 不是视频文件时 ok=false。
func mediaFileNameStem(name string) (string, bool) {
	rawExt := filepath.Ext(name)
	if _, ok := videoExtensions[strings.ToLower(rawExt)]; !ok {
		return "", false
	}
	stem := strings.TrimSuffix(name, rawExt)
	if inner := filepath.Ext(stem); inner != "" {
		if _, ok := videoExtensions[strings.ToLower(inner)]; ok {
			stem = strings.TrimSuffix(stem, inner)
		}
	}
	return stem, true
}

// sameMediaWork 判断两个归一化后的作品身份键是否属于同一部作品：只认完全相等。
//
// 必须保持「只认相等」，这就是「数字后缀算不同作品」那条例外的实现方式：
// 归一化只剥技术标记、不剪片名里的数字，所以 `示例片14` 与 `示例片141`、
// `复仇者联盟` 与 `复仇者联盟2`（A 是 B 的前缀、剩余只有数字）归一化后仍是两个
// 不同的键。任何前缀/相似度合并都会把它们并成一部，让 poster.jpg 分错片。
// 简繁/译名同样不合并。
func sameMediaWork(a, b string) bool {
	return a != "" && a == b
}

// workBracketBlockRe 匹配方括号/【】/花括号括起来的整段，多为字幕组名或站点标签。
var workBracketBlockRe = regexp.MustCompile(`\[[^\]]*\]|【[^】]*】|\{[^}]*\}|｛[^｝]*｝`)

// workMarkerTokenRe 匹配整段丢弃的季集/分盘标记（已小写）：
// s01e02 / s01 / e02 / ep02 / cd1 / disc1 / part1 / pt1。
var workMarkerTokenRe = regexp.MustCompile(`^(?:s\d{1,2}e\d{1,3}|s\d{1,2}|e\d{1,4}|ep\d{1,4}|cd\d{1,2}|disc\d{1,2}|part\d{1,3}|pt\d{1,3})$`)

// workCNMarkerTokenRe 匹配没被分隔符拆开的中文集号：第3集 / 第12話 / 第三集。
var workCNMarkerTokenRe = regexp.MustCompile(`^第[0-9一二三四五六七八九十百零两]+[集话話期]$`)

// workSeparators 是归一化时一律抹平的分隔符（含全角空格与制表符）。
const workSeparators = " \t\u3000._-—–·()（）[]【】{}｛｝"

// workVersionTokens 是版本类标记（分辨率/编码/片源/压制/音轨），归一化整段丢弃。
var workVersionTokens = map[string]struct{}{
	"2160p": {}, "1080p": {}, "1080i": {}, "720p": {}, "480p": {},
	"4k": {}, "uhd": {}, "hdr": {},
	"bluray": {}, "webdl": {}, "webrip": {}, "web": {}, "hdtv": {},
	"remux": {}, "proper": {}, "repack": {},
	"x264": {}, "x265": {}, "h264": {}, "h265": {}, "hevc": {},
	"aac": {}, "ac3": {}, "dts": {}, "flac": {},
}

// workLanguageTokens 是语言/字幕标记，归一化整段丢弃。
var workLanguageTokens = map[string]struct{}{
	"chs": {}, "cht": {}, "gb": {}, "big5": {}, "sc": {}, "tc": {},
	"简繁": {}, "简体": {}, "繁体": {}, "中字": {}, "国语": {}, "双语": {},
}

// workIdentityKey 把媒体文件名归一化成「作品身份」键：同一部作品的不同版本、
// 不同分盘、不同集号、不同字幕组名归一化后得到同一个键。
//
// 剥掉的标记（见 workVersionTokens / workLanguageTokens / workMarkerTokenRe）：
//   - 方括号/【】/花括号括起来的整段（字幕组名、站点标签）；
//   - 分辨率编码片源：2160p 1080p 1080i 720p 480p 4k uhd hdr bluray
//     web-dl webrip web hdtv remux proper repack x264 x265 h264 h265 hevc
//     aac ac3 dts flac；
//   - 分盘：cd1 cd2 disc1 part1 pt1（连同前面的分隔符）；
//   - 集号：S01E02 / E02 / EP02 / 第3集 / 第3話；
//   - 季号：S01 / Season 1；
//   - 语言字幕：chs cht gb big5 sc tc 简繁 简体 繁体 中字 国语 双语；
//   - 所有分隔符：空格 . _ - — – · () （） [] 【】。
//
// 片名本身（含片名里的数字，如「示例片3」）不做任何裁剪，也不做简繁/译名合并。
func workIdentityKey(stem string) string {
	s := strings.ToLower(strings.TrimSpace(stem))
	if s == "" {
		return ""
	}
	s = workBracketBlockRe.ReplaceAllString(s, " ")
	// 带连字符的复合标记先抹平，否则拆开后只剩 blu/ray、web/dl 这些残片。
	s = strings.NewReplacer("blu-ray", "bluray", "web-dl", "webdl", "web-rip", "webrip").Replace(s)
	tokens := strings.FieldsFunc(s, func(r rune) bool { return strings.ContainsRune(workSeparators, r) })
	kept := make([]string, 0, len(tokens))
	dropNextNumber := false
	for _, tok := range tokens {
		if dropNextNumber && isAllDigits(tok) {
			dropNextNumber = false
			continue
		}
		dropNextNumber = false
		switch tok {
		case "season", "s", "季", "第":
			// Season 1 / 第 3 集 里的数字与量词跟着一起丢。
			dropNextNumber = true
			continue
		case "集", "话", "話", "期":
			continue
		}
		if workMarkerTokenRe.MatchString(tok) || workCNMarkerTokenRe.MatchString(tok) {
			continue
		}
		if _, ok := workVersionTokens[tok]; ok {
			continue
		}
		if workLanguageToken(tok) {
			continue
		}
		kept = append(kept, tok)
	}
	return strings.Join(kept, "")
}

// workLanguageToken 判断一个 token 是不是纯语言/字幕标记。
// 除了单个标记（chs / 中字），还要吃掉连写形式：片名尾部常见「简繁中字」
// 「简体中字」「国语双语」这种没有分隔符的拼接，逐个剥掉已知标记后为空即判定。
func workLanguageToken(tok string) bool {
	if _, ok := workLanguageTokens[tok]; ok {
		return true
	}
	rest := tok
	for rest != "" {
		matched := ""
		for word := range workLanguageTokens {
			if len(word) > len(matched) && strings.HasPrefix(rest, word) {
				matched = word
			}
		}
		if matched == "" {
			return false
		}
		rest = rest[len(matched):]
	}
	return true
}

func firstAdultLooseImage(dir, kind string) string {
	if dir == "" {
		return ""
	}
	matches, _ := filepath.Glob(filepath.Join(dir, "*"))
	preferred := []string{}
	fallback := []string{}
	for _, path := range matches {
		ext := strings.ToLower(filepath.Ext(path))
		if ext != ".jpg" && ext != ".jpeg" && ext != ".png" && ext != ".webp" && ext != ".gif" && ext != ".bmp" && ext != ".tbn" && ext != ".img" {
			continue
		}
		name := strings.ToLower(strings.TrimSuffix(filepath.Base(path), ext))
		if kind == "poster" {
			if isRejectedPosterName(name) {
				continue
			}
			if strings.Contains(name, "poster") || strings.Contains(name, "cover") || strings.Contains(name, "folder") || strings.Contains(name, "movie") || strings.HasSuffix(name, "pl") {
				preferred = append(preferred, path)
			}
		} else if strings.Contains(name, "fanart") || strings.Contains(name, "backdrop") || strings.Contains(name, "background") || strings.Contains(name, "landscape") || strings.Contains(name, "jp") {
			preferred = append(preferred, path)
		}
		if kind != "poster" || likelyPosterImage(path) {
			fallback = append(fallback, path)
		}
	}
	if len(preferred) > 0 {
		return filepath.Clean(preferred[0])
	}
	if kind == "poster" && len(fallback) == 1 {
		return filepath.Clean(fallback[0])
	}
	return ""
}

// rejectedPosterTokens 是「本身没有识别性」的通用图片名：光盘面图、剧照、
// 背景图、演员肖像等。这类文件单独当海报没有任何意义。
//
// 已知取舍：片名与通用词同形时仍会被拒（例如片名本身就叫 portrait 的作品）。要区分「演员肖像 portrait.jpg」和「片名叫 Portrait」只能靠上下文，
// 这里选择保留原有意图——宁可少选一张图，也不要把人物肖像当成封面。
var rejectedPosterTokens = map[string]struct{}{
	"actor": {}, "actors": {}, "actress": {}, "cast": {}, "avatar": {},
	"portrait": {}, "person": {}, "sample": {}, "screenshot": {}, "screen": {},
	"still": {}, "scene": {}, "extrafanart": {}, "extrathumb": {},
	"fanart": {}, "backdrop": {}, "background": {}, "landscape": {},
	"banner": {}, "clearlogo": {}, "clearart": {}, "logo": {}, "disc": {},
}

// isPosterNameSeparator 把文件名切成词：空白、常见连接符与各类括号。
// 全角括号与中文标点也要切，否则「（fanart）」会被当成一个整词。
func isPosterNameSeparator(r rune) bool {
	switch r {
	case ' ', '\t', '\u00a0', '-', '_', '.', '/', '\\', ',', ';',
		'[', ']', '(', ')', '{', '}',
		'（', '）', '【', '】', '［', '］', '《', '》', '「', '」', '『', '』', '，', '、', '·':
		return true
	}
	return false
}

// isRejectedPosterName 判断候选名是不是无识别性的通用图片名。
//
// 必须按分隔符切词后逐词比较，不能用 strings.Contains：子串匹配会把
// discology、castleton、personaish、stillwaterish、scenery plays
// 这类片名一起拒掉（2026-12-23 实测 8 例），表现是
// 「磁盘上明明有 <stem>-poster.png，扫描却选不中，poster_url 留空或退回远程死链」。
func isRejectedPosterName(name string) bool {
	for _, token := range strings.FieldsFunc(strings.ToLower(name), isPosterNameSeparator) {
		if _, rejected := rejectedPosterTokens[token]; rejected {
			return true
		}
	}
	return false
}

// posterImageConfig 解码图片尺寸；文件打不开或格式识别失败时 ok=false。
func posterImageConfig(path string) (image.Config, bool) {
	var cfg image.Config
	file, err := os.Open(path) // #nosec G304 -- path is a discovered artwork sidecar under the configured library root.
	if err != nil {
		return cfg, false
	}
	defer file.Close()
	cfg, _, err = image.DecodeConfig(file)
	if err != nil || cfg.Width <= 0 || cfg.Height <= 0 {
		return cfg, false
	}
	return cfg, true
}

// minPosterEdge 过滤 1x1 之类的占位图（下载工具/失败请求留下的空图）。
const minPosterEdge = 64

func likelyPosterImage(path string) bool {
	cfg, ok := posterImageConfig(path)
	if !ok {
		// 历史行为：解不开就当可用，避免因个别编码不支持而丢掉整张海报。
		return true
	}
	if cfg.Width < minPosterEdge || cfg.Height < minPosterEdge {
		return false
	}
	return cfg.Height >= cfg.Width
}

// maxDirPosterAspect 是目录级通用海报（poster.jpg / folder.jpg）允许的最大
// 宽高比（宽/高）。这里只拒绝「横图」：竖版海报通常 0.6–0.72，音乐库的
// folder.jpg 是 200x200 方图（1.0），两者都是合法封面；1.2 以上基本是
// 剧照/截图（真实案例里 2911x1636、1920x1080 的图都被当成过海报）。
const maxDirPosterAspect = 1.2

// nonLandscapePosterImage 判定目录级通用名的图片能否当海报：只要不是横图
// （宽高比 < 1.2）就算数，竖版与方图都收。
// 解不开的图片沿用历史行为视为可用，避免个别编码不支持时把整张海报丢掉。
func nonLandscapePosterImage(path string) bool {
	cfg, ok := posterImageConfig(path)
	if !ok {
		return true
	}
	if cfg.Width < minPosterEdge || cfg.Height < minPosterEdge {
		return false
	}
	return float64(cfg.Width)/float64(cfg.Height) < maxDirPosterAspect
}

// explicitPosterImage 判定显式命名的海报（<stem>-poster.jpg 等）：
// 横版也接受，但必须不是占位小图。解不开的图片沿用历史行为视为可用，
// 避免个别编码不支持时把整张海报丢掉。
func explicitPosterImage(path string) bool {
	cfg, ok := posterImageConfig(path)
	if !ok {
		return true
	}
	return cfg.Width >= minPosterEdge && cfg.Height >= minPosterEdge
}

func fileExists(path string) bool {
	info, err := os.Stat(path)
	return err == nil && !info.IsDir()
}

func isHTTPURL(raw string) bool {
	u, err := url.Parse(raw)
	if err != nil {
		return false
	}
	return (u.Scheme == "http" || u.Scheme == "https") && u.Host != ""
}

func isLocalPath(raw string) bool {
	raw = strings.TrimSpace(raw)
	return raw != "" && !isHTTPURL(raw)
}
