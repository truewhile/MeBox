package service

import (
	"context"
	"os"
	"path/filepath"
	"regexp"
	"sort"
	"strconv"
	"strings"
	"sync"
	"time"

	"github.com/truewhile/MeBox/internal/model"
	"github.com/truewhile/MeBox/internal/repository"
)

// 剧集类库的「整部剧」封面。
//
// 剧集库里一条 media 记录是「一集」，它的 PosterURL 是这一集的剧照（横图，
// 例如 3840x2160 的「示例番剧 - S01E100 - 第 100 集.jpg」）—— 这对分集是对的，
// 不要改。但整部剧（Emby 的 Series 卡片、库封面）如果直接继承某一集的
// PosterURL，就会显示一张横着的剧照。剧根目录里其实有竖版海报：
//
//	剧集\示例番剧 (2024)\poster.jpg            1773x2364 竖版
//	剧集\示例番剧 (2024)\season01-poster.jpg   1773x2364
//	剧集\示例番剧 (2024)\Season 1\              ← 分集在这层
//
// 本文件负责「从媒体路径推出剧根 → 在剧根内找竖版海报」，series 分组
// (emby_series.go) 与库封面 (emby_artwork.go) 共用。
const (
	// seriesPosterPortraitAspect 是「算竖版」的宽高比上限（宽/高）。
	//
	// 2:3 的海报是 0.667、2:3 稍宽的 0.75 都合格；16:9 剧照 1.78、方形 1.0
	// 不合格。取 0.85 留一点余量给带白边的竖版海报。
	seriesPosterPortraitAspect = 0.85

	// seriesRootPosterCacheTTL 缓存「剧根 → 海报」的解析结果。
	//
	// 一次扫描会给上百部剧各解析一次，每次都要 open + DecodeConfig；
	// 首页刷新（73 个库的卡片 + 海报）会反复问同一批剧。TTL 取 10 分钟，
	// 与 libraryCoverSourceTTL 一致：换图后最迟 10 分钟生效。
	seriesRootPosterCacheTTL = 10 * time.Minute
	// seriesRootPosterCacheLimit 超过就整体丢弃，避免长跑进程无界增长。
	seriesRootPosterCacheLimit = 4000
)

var (
	// seriesSeasonPosterRE 匹配剧根下的整季海报：season01-poster.jpg。
	seriesSeasonPosterRE = regexp.MustCompile(`^season[\s._-]*(\d+)[\s._-]*poster\.(?:jpe?g|png|webp)$`)
)

// seriesRootPosterNames 是剧根主海报的候选文件名，按优先级排列。
var seriesRootPosterNames = []string{"poster.jpg", "poster.jpeg", "poster.png", "poster.webp"}

// seriesSeasonPoster 是一部剧根下的整季海报及其季号。
type seriesSeasonPoster struct {
	num  int
	path string
}

var seriesRootPosterCache = struct {
	mu    sync.Mutex
	items map[string]seriesRootPosterEntry
}{items: make(map[string]seriesRootPosterEntry)}

type seriesRootPosterEntry struct {
	poster    string
	expiresAt time.Time
}

func cachedSeriesRootPoster(root string) (string, bool) {
	seriesRootPosterCache.mu.Lock()
	defer seriesRootPosterCache.mu.Unlock()
	entry, ok := seriesRootPosterCache.items[root]
	if !ok || time.Now().After(entry.expiresAt) {
		if ok {
			delete(seriesRootPosterCache.items, root)
		}
		return "", false
	}
	return entry.poster, true
}

func rememberSeriesRootPoster(root, poster string) {
	seriesRootPosterCache.mu.Lock()
	defer seriesRootPosterCache.mu.Unlock()
	if len(seriesRootPosterCache.items) > seriesRootPosterCacheLimit {
		seriesRootPosterCache.items = make(map[string]seriesRootPosterEntry)
	}
	seriesRootPosterCache.items[root] = seriesRootPosterEntry{
		poster:    poster,
		expiresAt: time.Now().Add(seriesRootPosterCacheTTL),
	}
}

// seriesRootDir 从媒体文件路径推出「剧根」目录；推不出来返回空串。
//
//   - 所在目录是分集子目录（Season 1 / S01 / Specials / 特别篇 / SP）→ 剧根 = 上一层；
//   - 否则剧根 = 媒体所在目录（媒体直接摊在剧根下的平铺结构）。
//
// 只在剧根这一层找图，绝不继续往上走到库根。
func seriesRootDir(mediaPath string) string {
	trimmed := strings.TrimSpace(mediaPath)
	if trimmed == "" {
		return ""
	}
	dir := filepath.Dir(filepath.Clean(trimmed))
	if dir == "" || dir == "." || isPathRoot(dir) {
		return ""
	}
	name := strings.ToLower(strings.TrimSpace(filepath.Base(dir)))
	// 复用归组用的分集目录正则（Season 1 / S01 / Specials / 特别篇 / SP / OVA …）。
	if seriesSeasonDirRE.MatchString(name) {
		parent := filepath.Dir(dir)
		if parent == "" || parent == dir || parent == "." || isPathRoot(parent) {
			return ""
		}
		return parent
	}
	return dir
}

// isPathRoot 判断 path 是不是文件系统根（`/`、`C:\`、`.`）。
func isPathRoot(path string) bool {
	cleaned := filepath.Clean(path)
	return cleaned == "." || filepath.Dir(cleaned) == cleaned
}

// seriesRootPosterForDir 解析剧根目录的竖版海报（带缓存）。
//
// 取不到时返回空串，调用方按原逻辑兜底（继承成员行的 PosterURL）。
func seriesRootPosterForDir(root string) string {
	root = strings.TrimSpace(root)
	if root == "" {
		return ""
	}
	if cached, ok := cachedSeriesRootPoster(root); ok {
		return cached
	}
	poster := resolveSeriesRootPoster(root)
	rememberSeriesRootPoster(root, poster)
	return poster
}

// resolveSeriesRootPoster 在剧根目录内按优先级找竖版海报：
//
//  1. 剧根 poster.jpg（也接受 poster.jpeg / poster.png / poster.webp）；
//  2. 剧根 seasonNN-poster.jpg 里编号最小的那张；
//  3. 都没有返回空串。
//
// 每一张都必须通过竖版校验：横图（剧照、横版 fanart）宁可不用，交回调用方兜底。
func resolveSeriesRootPoster(root string) string {
	entries, err := os.ReadDir(root)
	if err != nil {
		return ""
	}
	byName := make(map[string]string, len(entries))
	seasonPosters := make([]seriesSeasonPoster, 0, 4)
	for _, entry := range entries {
		if entry.IsDir() {
			continue
		}
		name := strings.ToLower(strings.TrimSpace(entry.Name()))
		if name == "" {
			continue
		}
		full := filepath.Join(root, entry.Name())
		byName[name] = full
		if match := seriesSeasonPosterRE.FindStringSubmatch(name); match != nil {
			num, err := strconv.Atoi(match[1])
			if err != nil {
				continue
			}
			seasonPosters = append(seasonPosters, seriesSeasonPoster{num: num, path: full})
		}
	}
	for _, name := range seriesRootPosterNames {
		if path, ok := byName[name]; ok && isPortraitPosterFile(path) {
			return path
		}
	}
	sort.SliceStable(seasonPosters, func(i, j int) bool {
		if seasonPosters[i].num != seasonPosters[j].num {
			return seasonPosters[i].num < seasonPosters[j].num
		}
		return seasonPosters[i].path < seasonPosters[j].path
	})
	for _, item := range seasonPosters {
		if isPortraitPosterFile(item.path) {
			return item.path
		}
	}
	return ""
}

// isPortraitPosterFile 判断是不是竖版海报文件（宽/高 < seriesPosterPortraitAspect）。
//
// 远程地址、读不到、解码失败一律算「不是竖版」：拿不准尺寸时退回原来的继承
// 逻辑，总比把一张横图当成整部剧封面安全。
func isPortraitPosterFile(path string) bool {
	aspect, ok := localPosterAspect(path)
	if !ok || aspect <= 0 {
		return false
	}
	return aspect < seriesPosterPortraitAspect
}

// seriesGroupRootPoster 返回该剧集分组里第一部能找到剧根竖版海报的作品海报。
//
// 一个分组可能有多个剧根（同一部剧拆成「S01」「S02」两个目录），按成员顺序
// 逐个尝试，同一目录只解析一次。
func seriesGroupRootPoster(episodes []model.Media) string {
	seen := make(map[string]struct{}, 2)
	for i := range episodes {
		root := seriesRootDir(episodes[i].Path)
		if root == "" {
			continue
		}
		if _, ok := seen[root]; ok {
			continue
		}
		seen[root] = struct{}{}
		if poster := seriesRootPosterForDir(root); poster != "" {
			return poster
		}
	}
	return ""
}

// episodeLibraryRootPoster 给剧集类库挑一张「剧根竖版海报」当库封面。
//
// 库封面原本按 seriesArtworkScore 从成员行里挑一张，剧集库的成员行是分集，
// 挑到的往往是横版剧照。剧集库（tv / anime）优先用库内任一剧根的竖版
// poster.jpg；取不到返回空串，让调用方走原来的评分逻辑。
func (e *EmbyService) episodeLibraryRootPoster(ctx context.Context, lib *model.Library) string {
	if e == nil || e.repo == nil || e.repo.Media == nil || lib == nil {
		return ""
	}
	switch strings.ToLower(strings.TrimSpace(lib.Type)) {
	case "tv", "anime":
	default:
		return ""
	}
	rows, err := e.repo.Media.ListByLibrariesFilteredNoCount(ctx, []string{lib.ID}, 0, libraryCoverCandidatePool,
		repository.MediaQueryFilter{IncludeNSFW: true, PrimaryOnly: true})
	if err != nil || len(rows) == 0 {
		return ""
	}
	seen := make(map[string]struct{}, 8)
	for i := range rows {
		root := seriesRootDir(rows[i].Path)
		if root == "" {
			continue
		}
		if _, ok := seen[root]; ok {
			continue
		}
		seen[root] = struct{}{}
		if poster := seriesRootPosterForDir(root); poster != "" {
			return poster
		}
	}
	return ""
}
