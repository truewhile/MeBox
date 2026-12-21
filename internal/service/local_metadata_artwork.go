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
	"unicode"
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
// 只能靠目录结构推断归属，调用方需限制为单文件目录。
func localPosterGenericCandidates() []string {
	return []string{"poster", "folder", "cover", "movie", "show"}
}

// localPosterLooseCandidates 返回弱同名兜底候选：<stem>-cover / .cover / <stem>。
// 这些名字有可能是真海报，调用方用 explicitPosterImage 判定（横竖都认）。
func localPosterLooseCandidates(mediaPath string) []string {
	b := newPosterCandidateBuilder(16)
	for _, base := range mediaSidecarBaseVariants(mediaPath) {
		b.add(base + "-cover")
		b.add(base + ".cover")
		b.add(base)
	}
	return b.names
}

// localPosterThumbCandidates 返回「天生横图」的剧照名：<stem>-thumb / .thumb / thumb。
// 这类名字几乎一定是横版剧照，必须走 likelyPosterImage（Height>=Width）过滤，
// 否则会顶替同目录里真正的竖版 poster.jpg；只有确实找不到竖版图时，调用方才
// 拿它们做横版兜底，避免目录里本来就没有竖版图的场景退化成空海报。
func localPosterThumbCandidates(mediaPath string) []string {
	b := newPosterCandidateBuilder(8)
	for _, base := range mediaSidecarBaseVariants(mediaPath) {
		b.add(base + "-thumb")
		b.add(base + ".thumb")
	}
	b.add("thumb")
	return b.names
}

// localPosterCandidates 保留旧的合并视图：优先级从高到低。
func localPosterCandidates(mediaPath string) []string {
	out := localPosterPrimaryCandidates(mediaPath)
	out = append(out, localPosterGenericCandidates()...)
	out = append(out, localPosterLooseCandidates(mediaPath)...)
	return append(out, localPosterThumbCandidates(mediaPath)...)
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
	// 2) 目录级通用海报（poster.jpg 之类）只能靠猜。媒体目录若平铺了多部**不同
	//    作品**，用它会让每个条目显示同一张图（下载站平铺目录的常见情况），所以
	//    只在单一作品目录放行；剧根目录是剧级海报的正常位置，不受此限制。
	//    同一部片的多个清晰度/容器版本（xxx - 2160p.strm、xxx - 4k.strm）算一部，
	//    不能因为文件数 >1 就跳过自己的 poster.jpg。
	for _, dir := range dirs {
		if dir == mediaDir && countMediaWorksInDir(mediaDir) > 1 {
			continue
		}
		if localPoster := firstExistingPosterImage(dir, false, localPosterGenericCandidates()...); localPoster != "" {
			return localPoster
		}
	}
	// 3) 弱同名兜底：cover / <stem> 可能真是海报，横竖都认。
	loose := localPosterLooseCandidates(mediaPath)
	for _, dir := range dirs {
		if localPoster := firstExistingPosterImage(dir, true, loose...); localPoster != "" {
			return localPoster
		}
	}
	// 4) thumb 类天生横图：先只认竖版，避免横版剧照顶替竖版海报。
	thumbs := localPosterThumbCandidates(mediaPath)
	for _, dir := range dirs {
		if localPoster := firstExistingPosterImage(dir, false, thumbs...); localPoster != "" {
			return localPoster
		}
	}
	// 5) 目录里确实没有竖版图时，才退回横版 thumb（宁可横图，也别给空海报）。
	for _, dir := range dirs {
		if localPoster := firstExistingPosterImage(dir, true, thumbs...); localPoster != "" {
			return localPoster
		}
	}
	return ""
}

// firstExistingPosterImage 在 dir 里按名字顺序找第一张可用海报。
// explicit=true 时用于同名前缀海报：横版也接受，但要求能解码且不是占位小图；
// explicit=false 时用于目录级通用名：沿用竖图过滤，避免把横版截图当海报。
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
			if likelyPosterImage(path) {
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

// dirCountCache 是「按目录计数」的小缓存：平铺目录里每个媒体都会查询同一个目录，
// 不缓存就是 O(n²) 次 ReadDir。条目超过 4000 个时整体重置。
type dirCountCache struct {
	mu    sync.Mutex
	items map[string]dirCountEntry
}

type dirCountEntry struct {
	count     int
	expiresAt time.Time
}

const mediaDirCountTTL = 30 * time.Second

func newDirCountCache() *dirCountCache {
	return &dirCountCache{items: make(map[string]dirCountEntry)}
}

func (c *dirCountCache) get(key string, now time.Time) (int, bool) {
	c.mu.Lock()
	defer c.mu.Unlock()
	if entry, ok := c.items[key]; ok && now.Before(entry.expiresAt) {
		return entry.count, true
	}
	return 0, false
}

func (c *dirCountCache) put(key string, count int, now time.Time) {
	c.mu.Lock()
	defer c.mu.Unlock()
	if len(c.items) > 4000 {
		c.items = make(map[string]dirCountEntry)
	}
	c.items[key] = dirCountEntry{count: count, expiresAt: now.Add(mediaDirCountTTL)}
}

var (
	mediaDirFileCountCache = newDirCountCache()
	mediaDirWorkCountCache = newDirCountCache()
)

// countMediaFilesInDir counts the video files directly inside dir, stopping once
// more than one is found. It walks the real directory rather than reusing the
// loose-image glob because a shared folder may contain no images at all.
func countMediaFilesInDir(dir string) int {
	key := filepath.Clean(dir)
	now := time.Now()
	if count, ok := mediaDirFileCountCache.get(key, now); ok {
		return count
	}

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

	mediaDirFileCountCache.put(key, count, now)
	return count
}

// countMediaWorksInDir 统计目录里平铺了多少部**不同作品**，用于判断目录级
// poster.jpg 能不能归给当前条目。判断依据是作品数而不是文件数：同一部片的
// 多个清晰度/容器版本（xxx - 2160p.strm、xxx - 4k.strm）归一到同一标题键，
// 只算一部；不同作品（a.strm、b.strm）才算多部。
// 结果缓存 30 秒，理由同 countMediaFilesInDir。
func countMediaWorksInDir(dir string) int {
	key := filepath.Clean(dir)
	now := time.Now()
	if count, ok := mediaDirWorkCountCache.get(key, now); ok {
		return count
	}

	entries, err := os.ReadDir(key)
	works := make(map[string]struct{}, 2)
	if err == nil {
		for _, entry := range entries {
			if entry.IsDir() {
				continue
			}
			if _, ok := videoExtensions[strings.ToLower(filepath.Ext(entry.Name()))]; !ok {
				continue
			}
			works[mediaWorkKey(entry.Name())] = struct{}{}
			if len(works) > 1 {
				break // 只需要判断「超过一部」，剩下的不用数
			}
		}
	}
	count := len(works)

	mediaDirWorkCountCache.put(key, count, now)
	return count
}

// mediaWorkKey 把媒体文件名归一成「作品键」：剥掉分辨率 / 编码 / 容器 / 字幕 /
// 分盘标记，让同一部片的多版本折叠成同一个键。归一化沿用版本身份的
// mediaVersionTitleKey（CleanVersionTitle 只去噪、不丢数字），标题里的编号
// 仍然保留，所以「系列作品 1」「系列作品 2」不会被折成同一部。
func mediaWorkKey(name string) string {
	stem := mediaFileStem(name)
	if stem == "" {
		stem = strings.TrimSpace(strings.TrimSuffix(name, filepath.Ext(name)))
	}
	key := ""
	if titleKey, _ := mediaVersionTitleKey(stem); titleKey != "" {
		key = titleKey
	} else {
		// 标题被剥空（例如只剩单字母的「X.2022.2160p」）：退回只删发布标记、
		// 保留全部 token 的键，避免同一部片的多版本被算成两部。
		key = mediaWorkKeyKeepAllTokens(stem)
	}
	if stripped := stripDiscMarkerTokens(key); stripped != "" {
		return stripped
	}
	return key
}

// discMarkerTokenPattern 匹配分盘 / 分段标记：cd1 disc2 disk1 part1 pt2 vol3 volume4。
// 只匹配「整 token 就是标记 + 编号」的形式，所以 ABCD-1234 拆出来的 abcd / 1234
// 不会命中，SD-123 也不会。
var discMarkerTokenPattern = regexp.MustCompile(`^(?:cd|disc|disk|part|pt|vol|volume)\d{1,3}$`)

// stripDiscMarkerTokens 从已按空格分好的作品键里删掉分盘标记 token。
// 归一化阶段分隔符（- _ . 空格）已经拆成独立 token，因此「-cd1」「_cd1」
// 「.cd1」「 cd1」都会变成单独的 cd1 被剥掉，而标题里的 abcd / cdn 这类
// 连续字母不受影响。全被剥空时返回空串，由调用方回退到剥之前的结果。
func stripDiscMarkerTokens(key string) string {
	fields := strings.Fields(key)
	out := fields[:0]
	for _, field := range fields {
		if discMarkerTokenPattern.MatchString(field) {
			continue
		}
		out = append(out, field)
	}
	return strings.Join(out, " ")
}

func mediaWorkKeyKeepAllTokens(stem string) string {
	lower := strings.ToLower(strings.TrimSpace(stem))
	for _, pat := range versionTitleDropPatterns {
		lower = pat.ReplaceAllString(lower, " ")
	}
	for _, pat := range multiWordNoise {
		lower = pat.ReplaceAllString(lower, " ")
	}
	fields := strings.FieldsFunc(lower, func(r rune) bool { return !unicode.IsLetter(r) && !unicode.IsDigit(r) })
	out := fields[:0]
	for _, field := range fields {
		if _, noise := noiseTokenSet[field]; noise {
			continue
		}
		if _, release := releaseBoundaryTokenSet[field]; release {
			continue
		}
		if dynamicReleaseBoundaryTokenRE.MatchString(field) {
			continue
		}
		if _, ext := videoExtensions["."+field]; ext {
			continue
		}
		out = append(out, field)
	}
	return strings.Join(out, " ")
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

func isRejectedPosterName(name string) bool {
	name = strings.ToLower(name)
	rejected := []string{
		"actor", "actors", "actress", "cast", "avatar", "portrait", "person",
		"sample", "screenshot", "screen", "still", "scene", "extrafanart", "extrathumb",
		"fanart", "backdrop", "background", "landscape", "banner", "clearlogo", "clearart", "logo", "disc",
	}
	for _, token := range rejected {
		if strings.Contains(name, token) {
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
