package service

import (
	"os"
	"path/filepath"
	"strings"
	"sync"
	"time"
)

// personLocalImageRoots 是 Emby 本地人物头像（people）目录的候选位置。
//
// 只列标准安装位置，不写任何个人部署路径；需要指向自定义目录时用环境变量
// MEBOX_EMBY_PEOPLE_DIR 覆盖（优先级最高）。变量而非常量：单测可以整体替换。
var personLocalImageRoots = defaultPersonLocalImageRoots()

func defaultPersonLocalImageRoots() []string {
	roots := make([]string, 0, 5)
	if custom := os.Getenv("MEBOX_EMBY_PEOPLE_DIR"); custom != "" {
		roots = append(roots, custom)
	}
	roots = append(roots,
		filepath.Join(`C:\ProgramData\Emby-Server\programdata\metadata\people`),
		filepath.Join(os.Getenv("APPDATA"), "Emby-Server", "programdata", "metadata", "people"),
		"/var/lib/emby/metadata/people",
		"/config/metadata/people",
	)
	return roots
}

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

// PersonLocalImagePath 在 Emby 的 people 目录里找该演员的头像文件。
//
// Emby 的目录结构是 people\<首字或首字母>\<演员名>-tmdb-<id>\folder.jpg|png，
// MeBox 的人员表只有名字（大多数没有 tmdb id），所以按「名字 + -tmdb- 前缀」
// 匹配。找不到、没权限、目录不存在都返回空串，调用方按「没有头像」处理。
func PersonLocalImagePath(name string) string {
	name = strings.TrimSpace(name)
	if name == "" {
		return ""
	}
	now := time.Now()
	personLocalImageCache.mu.RLock()
	if entry, ok := personLocalImageCache.items[name]; ok && now.Before(entry.expiresAt) {
		personLocalImageCache.mu.RUnlock()
		return entry.path
	}
	personLocalImageCache.mu.RUnlock()

	path := findPersonLocalImage(name)

	personLocalImageCache.mu.Lock()
	if len(personLocalImageCache.items) > 20000 {
		personLocalImageCache.items = make(map[string]personLocalImageEntry)
	}
	personLocalImageCache.items[name] = personLocalImageEntry{path: path, expiresAt: now.Add(personLocalImageTTL)}
	personLocalImageCache.mu.Unlock()
	return path
}

func findPersonLocalImage(name string) string {
	for _, bucket := range personBucketCandidates(name) {
		for _, root := range personLocalImageRoots {
			root = strings.TrimSpace(root)
			if root == "" {
				continue
			}
			dir := filepath.Join(root, bucket)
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
	}
	return ""
}

// personBucketCandidates 返回 Emby 可能用来分桶的首字符写法：原样、小写、大写。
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
