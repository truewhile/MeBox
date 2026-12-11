package service

import (
	"os"
	"path/filepath"
	"strings"
	"sync"
	"time"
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
// folder.jpg|jpeg|png。rootDir 来自 media.person_avatar_dir，留空即不启用本地兜底。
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

func findPersonLocalImage(rootDir, name string) string {
	for _, bucket := range personBucketCandidates(name) {
		dir := filepath.Join(rootDir, bucket)
		entries, err := os.ReadDir(dir)
		if err != nil {
			continue
		}
		prefix := name + "-tmdb-"
		for _, entry := range entries {
			if !entry.IsDir() || !strings.HasPrefix(entry.Name(), prefix) {
				continue
			}
			abs := filepath.Join(dir, entry.Name())
			for _, candidate := range []string{"folder.jpg", "folder.jpeg", "folder.png"} {
				file := filepath.Join(abs, candidate)
				if info, err := os.Stat(file); err == nil && !info.IsDir() && info.Size() > 0 {
					return file
				}
			}
		}
	}
	return ""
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
