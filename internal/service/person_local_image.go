package service

import (
	"os"
	"path/filepath"
	"sort"
	"strconv"
	"strings"
	"sync"
	"time"
	"unicode"

	"go.uber.org/zap"
	"golang.org/x/text/unicode/norm"
)

// personLocalImageTTL 是路径缓存的存活时间：扫描期间新增头像能在十分钟内被看到。
const personLocalImageTTL = 10 * time.Minute

// personLocalImageIndexRetry 是「tmdb id 索引」构建失败后的重试间隔。
// 目录读不了（权限、临时卸载）时不建议每个请求都去扫一遍，降级一分钟再重试。
const personLocalImageIndexRetry = time.Minute

// personLocalImageMaxIndexRoots 限制索引按 rootDir 缓存的份数：正常只配置一个目录，
// 运行期改配置会留下旧 root 的索引，超过这个数就整体丢弃重建，避免无限增长。
const personLocalImageMaxIndexRoots = 8

var personLocalImageCache = struct {
	mu    sync.RWMutex
	items map[string]personLocalImageEntry
}{items: make(map[string]personLocalImageEntry)}

type personLocalImageEntry struct {
	path      string
	expiresAt time.Time
}

// personLocalAvatarDir 是索引里的一个「与 TMDb id 关联、且带可用封面」的人员目录。
type personLocalAvatarDir struct {
	image   string // folder.jpg|jpeg|png 的完整路径
	dir     string // 人员目录完整路径，既是字典序依据，也是排查时的标识
	nameKey string // 目录名去掉 -tmdb-<id> 后缀再归一化，用于「主体与 person 名相等」判定
}

// personLocalAvatarIndex 是 rootDir 下的 tmdb id → 人员目录映射，懒建、带 TTL。
//
// degraded 为真时表示这次构建失败（根目录读不了），调用方直接退回按名字查找，
// 不要拿半份索引去猜。
type personLocalAvatarIndex struct {
	dirs      map[int64][]personLocalAvatarDir
	degraded  bool
	expiresAt time.Time
}

var personLocalAvatarIndexes = struct {
	mu    sync.RWMutex
	build sync.Mutex // 串行化构建，避免首次并发请求同时扫描上万目录
	roots map[string]personLocalAvatarIndex
}{roots: make(map[string]personLocalAvatarIndex)}

// personLocalAvatarIndexBuild 可被测试替换，用来验证「索引构建失败 → 退回名字逻辑」。
var personLocalAvatarIndexBuild = buildPersonLocalAvatarIndex

// PersonLocalImagePath 在配置的本地人物头像目录里找该演员的头像文件。
//
// 目录约定与 Emby 的 metadata/people 一致：<root>/<首字或首字母>/<演员名>-tmdb-<id>/
// folder.jpg|jpeg|png；同时兼容没有 -tmdb- 后缀的裸名字目录 <root>/<首字>/<演员名>/。
// rootDir 来自 media.person_avatar_dir，留空即不启用本地兜底。
//
// 查找顺序：
//  1. 按 tmdbID 命中索引里同 id 的目录（跨桶有效：中文名分到「汤」桶、
//     目录名却是拉丁原名落在「T」桶时也能命中，也不会因为名字撞车显示别人的脸）；
//  2. <name>-tmdb- 前缀；
//  3. 归一化后的裸名字目录。
//
// altNames 传人员原名等别名，只在「同 id 多目录」时用于挑选与人员名一致的目录，
// 不参与前缀/裸名字匹配，所以不传也不会改变既有命中集合。
// 找不到、没权限、目录不存在都返回空串，调用方按「没有头像」处理。
func PersonLocalImagePath(rootDir, name string, tmdbID int64, altNames ...string) string {
	rootDir = strings.TrimSpace(rootDir)
	name = strings.TrimSpace(name)
	if rootDir == "" || name == "" {
		return ""
	}
	key := personLocalImageCacheKey(rootDir, name, tmdbID, altNames)

	now := time.Now()
	personLocalImageCache.mu.RLock()
	if entry, ok := personLocalImageCache.items[key]; ok && now.Before(entry.expiresAt) {
		personLocalImageCache.mu.RUnlock()
		return entry.path
	}
	personLocalImageCache.mu.RUnlock()

	path := findPersonLocalImageByNameOrID(rootDir, name, tmdbID, altNames)

	personLocalImageCache.mu.Lock()
	if len(personLocalImageCache.items) > 20000 {
		personLocalImageCache.items = make(map[string]personLocalImageEntry)
	}
	personLocalImageCache.items[key] = personLocalImageEntry{path: path, expiresAt: now.Add(personLocalImageTTL)}
	personLocalImageCache.mu.Unlock()
	return path
}

// personLocalImageCacheKey 必须带上 tmdbID 与别名：同一个名字配不同 id 会解析到不同目录，
// 只按名字缓存会把别人的脸缓存给这个人。
func personLocalImageCacheKey(rootDir, name string, tmdbID int64, altNames []string) string {
	var b strings.Builder
	b.WriteString(rootDir)
	b.WriteByte(0)
	b.WriteString(name)
	b.WriteByte(0)
	b.WriteString(strconv.FormatInt(tmdbID, 10))
	for _, alt := range altNames {
		b.WriteByte(0)
		b.WriteString(alt)
	}
	return b.String()
}

// findPersonLocalImageByNameOrID 先按 tmdb id 查索引，查不到（或索引降级）再按名字找。
func findPersonLocalImageByNameOrID(rootDir, name string, tmdbID int64, altNames []string) string {
	if idx, ok := personLocalAvatarIndexFor(rootDir); ok {
		if file := idx.find(tmdbID, personLocalNameKeys(name, altNames)); file != "" {
			return file
		}
	}
	// 索引里没有这个 id，或者索引构建失败：退回既有两轮逻辑，保证命中集合只增不减。
	return findPersonLocalImage(rootDir, name)
}

// find 在索引里定位某个 tmdb id 的头像；同 id 多目录时按固定规则挑一个。
//
// 规则：优先目录名主体与人员名（或原名）归一后相等的；都不等高时取目录路径字典序
// 最小的。build 阶段已按路径排好序，所以「第一个」是确定值——不这样排序的话，
// os.ReadDir 的返回顺序在跨平台/跨文件系统时不保证一致，同一个人会一会儿这张、
// 一会儿那张，前端看到的头像就会抖。
func (idx personLocalAvatarIndex) find(tmdbID int64, nameKeys []string) string {
	if tmdbID <= 0 || len(idx.dirs) == 0 {
		return ""
	}
	list := idx.dirs[tmdbID]
	if len(list) == 0 {
		return ""
	}
	if len(list) == 1 {
		return list[0].image
	}
	for _, key := range nameKeys {
		if key == "" {
			continue
		}
		for _, candidate := range list {
			if candidate.nameKey == key {
				return candidate.image
			}
		}
	}
	return list[0].image
}

// personLocalNameKeys 把人员名与原名归一成候选键，按优先级去重（名字优先于原名）。
func personLocalNameKeys(name string, altNames []string) []string {
	keys := make([]string, 0, 1+len(altNames))
	seen := make(map[string]struct{}, 1+len(altNames))
	for _, candidate := range append([]string{name}, altNames...) {
		key := personNameKey(candidate)
		if key == "" {
			continue
		}
		if _, dup := seen[key]; dup {
			continue
		}
		seen[key] = struct{}{}
		keys = append(keys, key)
	}
	return keys
}

// personLocalAvatarIndexFor 取 rootDir 的索引；过期或没有就在锁外构建一份。
//
// 第二个返回值表示「索引可用」：构建失败时为 false，调用方退回按名字查找。
func personLocalAvatarIndexFor(rootDir string) (personLocalAvatarIndex, bool) {
	now := time.Now()
	personLocalAvatarIndexes.mu.RLock()
	if idx, ok := personLocalAvatarIndexes.roots[rootDir]; ok && now.Before(idx.expiresAt) {
		personLocalAvatarIndexes.mu.RUnlock()
		return idx, !idx.degraded
	}
	personLocalAvatarIndexes.mu.RUnlock()

	personLocalAvatarIndexes.build.Lock()
	defer personLocalAvatarIndexes.build.Unlock()

	// 等锁期间可能已经有人建好了，复查一次再扫盘。
	now = time.Now()
	personLocalAvatarIndexes.mu.RLock()
	if idx, ok := personLocalAvatarIndexes.roots[rootDir]; ok && now.Before(idx.expiresAt) {
		personLocalAvatarIndexes.mu.RUnlock()
		return idx, !idx.degraded
	}
	personLocalAvatarIndexes.mu.RUnlock()

	idx := personLocalAvatarIndexBuild(rootDir)

	personLocalAvatarIndexes.mu.Lock()
	if len(personLocalAvatarIndexes.roots) > personLocalImageMaxIndexRoots {
		personLocalAvatarIndexes.roots = make(map[string]personLocalAvatarIndex, 1)
	}
	personLocalAvatarIndexes.roots[rootDir] = idx
	personLocalAvatarIndexes.mu.Unlock()
	return idx, !idx.degraded
}

// buildPersonLocalAvatarIndex 扫两层目录（<root>/<桶>/<人>-tmdb-<id>/）建 id 索引。
//
// 只收录带可用封面（folder.jpg|jpeg|png 且非空）的目录：空壳目录收进来会让
// id 命中返回一个不存在的文件，反而不如继续走名字逻辑。
// 根目录读不了算构建失败（degraded）；单个桶读不了只跳过那一个桶。
func buildPersonLocalAvatarIndex(rootDir string) personLocalAvatarIndex {
	now := time.Now()
	buckets, err := os.ReadDir(rootDir)
	if err != nil {
		zap.L().Debug("person local image index degraded",
			zap.String("root", rootDir), zap.Error(err))
		return personLocalAvatarIndex{degraded: true, expiresAt: now.Add(personLocalImageIndexRetry)}
	}

	dirs := make(map[int64][]personLocalAvatarDir, 4096)
	for _, bucket := range buckets {
		if !bucket.IsDir() {
			continue
		}
		bucketDir := filepath.Join(rootDir, bucket.Name())
		entries, err := os.ReadDir(bucketDir)
		if err != nil {
			continue
		}
		for _, entry := range entries {
			if !entry.IsDir() {
				continue
			}
			id, ok := personDirTMDBID(entry.Name())
			if !ok {
				continue
			}
			full := filepath.Join(bucketDir, entry.Name())
			image := personFolderImage(full)
			if image == "" {
				continue
			}
			dirs[id] = append(dirs[id], personLocalAvatarDir{
				image:   image,
				dir:     full,
				nameKey: personNameKey(personDirBody(entry.Name())),
			})
		}
	}

	for id, list := range dirs {
		sort.Slice(list, func(i, j int) bool { return list[i].dir < list[j].dir })
		dirs[id] = list
	}
	return personLocalAvatarIndex{dirs: dirs, expiresAt: now.Add(personLocalImageTTL)}
}

// personDirTMDBID 从 Emby 风格目录名 <名字>-tmdb-<id> 里取 id；取不到返回 false。
func personDirTMDBID(dirName string) (int64, bool) {
	idx := strings.LastIndex(dirName, "-tmdb-")
	if idx < 0 {
		return 0, false
	}
	id, err := strconv.ParseInt(dirName[idx+len("-tmdb-"):], 10, 64)
	if err != nil || id <= 0 {
		return 0, false
	}
	return id, true
}

// personDirBody 取目录名去掉 -tmdb-<id> 后缀的主体，即演员名部分。
func personDirBody(dirName string) string {
	if idx := strings.LastIndex(dirName, "-tmdb-"); idx > 0 {
		return dirName[:idx]
	}
	return dirName
}

// findPersonLocalImage 先按 <name>-tmdb-<id> 前缀找，再按归一化后的裸名字目录找。
//
// 两轮顺序固定：-tmdb- 目录优先，保持既有命中集合不变（同一个演员两种目录都存在时，
// 带 tmdb id 的那份更精确）。桶名候选沿用 personBucketCandidates，不做改动。
func findPersonLocalImage(rootDir, name string) string {
	key := personNameKey(name)

	type bucketDir struct {
		dir     string
		entries []os.DirEntry
	}
	var buckets []bucketDir
	for _, bucket := range personBucketCandidates(name) {
		dir := filepath.Join(rootDir, bucket)
		entries, err := os.ReadDir(dir)
		if err != nil {
			continue
		}
		buckets = append(buckets, bucketDir{dir: dir, entries: entries})
	}
	if len(buckets) == 0 {
		return ""
	}

	// 第一轮：<name>-tmdb-<id>，按原样字符串前缀匹配。
	prefix := name + "-tmdb-"
	for _, bucket := range buckets {
		for _, entry := range bucket.entries {
			if !entry.IsDir() || !strings.HasPrefix(entry.Name(), prefix) {
				continue
			}
			if file := personFolderImage(filepath.Join(bucket.dir, entry.Name())); file != "" {
				return file
			}
		}
	}

	// 第二轮：裸名字目录，只比归一化后的键（大小写、全角半角、空白、零宽差异）。
	if key == "" {
		return ""
	}
	for _, bucket := range buckets {
		for _, entry := range bucket.entries {
			if !entry.IsDir() || personNameKey(entry.Name()) != key {
				continue
			}
			if file := personFolderImage(filepath.Join(bucket.dir, entry.Name())); file != "" {
				return file
			}
		}
	}
	return ""
}

// personFolderImage 返回目录里第一个存在的非空 folder.jpg|jpeg|png，没有则返回空串。
// 目录名对了但没有可用封面（空壳目录、0 字节占位文件）时返回空串，让调用方继续找下一个候选。
func personFolderImage(dir string) string {
	for _, candidate := range []string{"folder.jpg", "folder.jpeg", "folder.png"} {
		file := filepath.Join(dir, candidate)
		if info, err := os.Stat(file); err == nil && !info.IsDir() && info.Size() > 0 {
			return file
		}
	}
	return ""
}

// personNameKey 把演员名归一成裸目录比对用的键：
// NFKC（全角→半角、兼容字符→基本字符）→ 丢掉所有空白与零宽字符 → 小写。
//
// 前缀匹配仍走原样比较，避免改变既有命中集合。
func personNameKey(name string) string {
	if name == "" {
		return ""
	}
	var b strings.Builder
	b.Grow(len(name))
	for _, r := range norm.NFKC.String(name) {
		switch r {
		case '\u200b', '\u200c', '\u200d', '\u2060', '\u180e', '\ufeff':
			// 零宽空格 / 零宽连接符 / word joiner 等不可见字符
			continue
		}
		if unicode.IsSpace(r) {
			continue
		}
		b.WriteRune(r)
	}
	return strings.ToLower(b.String())
}

// personBucketCandidates 返回可能的桶名写法：原样、小写、大写。
// 中文只有原样一种，英文 Emby 历史上既见过大写也见过小写。
func personBucketCandidates(name string) []string {
	runes := []rune(name)
	if len(runes) == 0 {
		return nil
	}
	first := string(runes[0])
	out := []string{first}
	if lower := strings.ToLower(first); lower != first {
		out = append(out, lower)
	}
	if upper := strings.ToUpper(first); upper != first {
		out = append(out, upper)
	}
	return out
}
