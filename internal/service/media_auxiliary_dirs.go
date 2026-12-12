package service

import (
	"path/filepath"
	"strings"
)

// auxiliaryMediaFolderKeys 收录「正片之外的素材」目录名。中英文写法都覆盖：
// 比较前先归一化——转小写并去掉空格与 . _ - 分隔符，所以 "Behind The Scenes"、
// "behind.the.scenes"、"behind_the_scenes"、"BEHIND_THE_SCENES" 命中同一项。
//
// `特典` 故意不收：中文库里它常被用来放正经 OVA / SP（见 scraper_query_paths.go
// 的 isTheatricalFolder，特典类目录会被当成正片的一部分），排除掉会把正常内容
// 一起挡在库外。`幕后` 同理不收——单用太含糊，靠 `幕后花絮` 覆盖即可。
//
// 这些目录里的视频属于附属资源，按 Emby / Jellyfin 的约定不该算独立影片。
// 扫描器原先只看扩展名，云盘库里的 /behind the scenes/ 往往躺着成百上千个
// fanart 指针，一次扫描就把整库淹没（每个指针都被当成一部新片入库）。
// extrafanart 没有出现这个问题只是因为那些目录里全是图片，被扩展名过滤挡掉了，
// 并不存在「附属目录排除规则」——排除规则是从这里开始的。
var auxiliaryMediaFolderKeys = map[string]struct{}{
	"behindthescenes": {},
	"extra":           {},
	"extras":          {},
	"featurette":      {},
	"featurettes":     {},
	"trailer":         {},
	"trailers":        {},
	"花絮":              {},
	"幕后花絮":            {},
	"预告":              {},
	"预告片":             {},
}

// isAuxiliaryMediaFolder 判断单个目录名是否属于附属资源目录。
func isAuxiliaryMediaFolder(name string) bool {
	key := strings.ToLower(strings.TrimSpace(name))
	key = strings.NewReplacer(" ", "", ".", "", "_", "", "-", "").Replace(key)
	if key == "" {
		return false
	}
	_, ok := auxiliaryMediaFolderKeys[key]
	return ok
}

// pathSitsInAuxiliaryFolder 判断 path 相对 libraryRoot 是否落在附属资源目录下。
// 根目录自身不参与判断：把一个库整体放在名为 Extras 的目录里是合法用法，
// 该跳过的只有根以下的子目录。
//
// 根内判定复用 pathWithin，不自己写前缀比较：`<root>/..先导集/behind the
// scenes/x.strm` 这类名字以两个点开头的目录，按 ".." 前缀判断会被误判成
// 「在根外」，从而漏跳过（fail-open）。
func pathSitsInAuxiliaryFolder(path, libraryRoot string) bool {
	if strings.TrimSpace(libraryRoot) == "" {
		return false
	}
	cleanRoot := filepath.Clean(libraryRoot)
	cleanPath := filepath.Clean(path)
	if !pathWithin(cleanPath, cleanRoot) {
		return false
	}
	rel, err := filepath.Rel(cleanRoot, cleanPath)
	if err != nil || rel == "." {
		// rel == "." 说明 path 就是库根自身，按上面的口径不跳过。
		return false
	}
	dir := filepath.Dir(rel)
	if dir == "." || dir == "" {
		return false
	}
	for _, part := range strings.Split(dir, string(filepath.Separator)) {
		if isAuxiliaryMediaFolder(part) {
			return true
		}
	}
	return false
}
