package service

import (
	"os"
	"path/filepath"
	"strings"
	"sync"
	"time"
	"unicode"

	"golang.org/x/text/unicode/norm"
)

// personLocalImageTTL 是路径缓存的存活时间：扫描期间新增头像能在十分钟内被看到。
const personLocalImageTTL = 10 * time.Minute

var personLocalImageCache = struct {
	mu    sync.RWMutex
	items map[string]personLocalImageEntry
}{items: make(map[string]personLocalImageEntry)}

type personLocalImageEntry struct {
	path      string
	expiresAt time.Time
}

// PersonLocalImagePath 在配置的本地人物头像目录里找该演员的头像文件。
//
// 目录约定与 Emby 的 metadata/people 一致：<root>/<首字或首字母>/<演员名>-tmdb-<id>/
// folder.jpg|jpeg|png；同时兼容没有 -tmdb- 后缀的裸名字目录 <root>/<首字>/<演员名>/。
// rootDir 来自 media.person_avatar_dir，留空即不启用本地兜底。
// 找不到、没权限、目录不存在都返回空串，调用方按「没有头像」处理。
func PersonLocalImagePath(rootDir, name string) string {
	rootDir = strings.TrimSpace(rootDir)
	name = strings.TrimSpace(name)
	if rootDir == "" || name == "" {
		return ""
	}
	key := rootDir + "\x00" + name

	now := time.Now()
	personLocalImageCache.mu.RLock()
	if entry, ok := personLocalImageCache.items[key]; ok && now.Before(entry.expiresAt) {
		personLocalImageCache.mu.RUnlock()
		return entry.path
	}
	personLocalImageCache.mu.RUnlock()

	path := findPersonLocalImage(rootDir, name)

	personLocalImageCache.mu.Lock()
	if len(personLocalImageCache.items) > 20000 {
		personLocalImageCache.items = make(map[string]personLocalImageEntry)
	}
	personLocalImageCache.items[key] = personLocalImageEntry{path: path, expiresAt: now.Add(personLocalImageTTL)}
	personLocalImageCache.mu.Unlock()
	return path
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
// 只用于裸名字目录，-tmdb- 前缀匹配仍走原样比较，避免改变既有命中集合。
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
