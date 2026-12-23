package service

import (
	"image"
	_ "image/gif"
	_ "image/jpeg"
	_ "image/png"
	"net/url"
	"os"
	"path/filepath"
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

// localPosterLooseCandidates 返回兜底候选：弱同名（cover/base/thumb）与 thumb。
// 它们容易和剧照/横图混淆，所以排在通用海报之后。
func localPosterLooseCandidates(mediaPath string) []string {
	b := newPosterCandidateBuilder(16)
	for _, base := range mediaSidecarBaseVariants(mediaPath) {
		b.add(base + "-cover")
		b.add(base + ".cover")
		b.add(base)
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
	// 2) 目录级通用海报（poster.jpg 之类）只能靠猜。媒体目录若平铺了多部片子，
	//    用它会让每个条目显示同一张图（下载站平铺目录的常见情况），所以只在
	//    单文件目录放行；剧根目录是剧级海报的正常位置，不受此限制。
	for _, dir := range dirs {
		if dir == mediaDir && countMediaFilesInDir(mediaDir) > 1 {
			continue
		}
		if localPoster := firstExistingPosterImage(dir, false, localPosterGenericCandidates()...); localPoster != "" {
			return localPoster
		}
	}
	// 3) 弱同名与 thumb 兜底（容易和剧照混淆，最后才用）。
	loose := localPosterLooseCandidates(mediaPath)
	for _, dir := range dirs {
		if localPoster := firstExistingPosterImage(dir, true, loose...); localPoster != "" {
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
