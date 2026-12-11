// Package service — 多段合并（cd2 / Part2 / disc3 …）。
//
// 同一个影片被拆成多个文件时（FC2-1249328-cd2.strm、Movie Part2.mkv …），
// 扫描器会把它们各自落成一条 media 行，列表里就会出现「同一部片几条」，
// 库条目数比 Emby 多。这里的做法是：
//
//  1. 归一化出「组键 + 段号」：去掉扩展名，剥掉尾部分段后缀得到 base，
//     PartGroup = 目录相对库根路径 + "/" + base（小写），PartIndex = 段号；
//  2. 同组里段号最小的行 IsPrimary=true，其余 false；
//  3. 列表 / 计数只认 is_primary=1，详情页再按 PartGroup 把分段列出来。
//
// 播放链路完全不变：每个分段仍是独立的 media 行，仍用 /api/stream/:id。
package service

import (
	"context"
	"os"
	"path/filepath"
	"regexp"
	"sort"
	"strconv"
	"strings"

	"go.uber.org/zap"

	"github.com/truewhile/MeBox/internal/model"
	"github.com/truewhile/MeBox/internal/repository"
)

// mediaPartSuffixPattern 匹配文件名尾部的分段后缀。
//
// 覆盖 -cd2 / -CD2 / -cd-2 / -disc2 / -part2 / " Part2" / -pt2 / -vol3 等写法：
// 分隔符（空格、点、下划线、连字符）→ 关键字 → 可选分隔符 → 段号。
// 段号限定 1-3 位，避免把 "Movie 2024" 这类年份当成段号。
var mediaPartSuffixPattern = regexp.MustCompile(`(?i)[\s._-](cd|disc|disk|part|pt|vol|volume)[\s._-]?(\d{1,3})$`)

// SplitMediaPartName 把文件名拆成 (base, 段号)。
//
// 没有分段后缀时返回 (去扩展名的原名, 1)，调用方据此把主文件视为第 1 段。
// 拆完 base 为空（例如文件名就是 "cd2.mkv"）时退回原名：宁可不成组，也不能
// 让一整批不相关的文件因为空 base 被合并成一条。
func SplitMediaPartName(name string) (string, int) {
	trimmed := strings.TrimSpace(name)
	if trimmed == "" {
		return "", 1
	}
	stem := trimmed
	if ext := filepath.Ext(stem); ext != "" {
		stem = strings.TrimSuffix(stem, ext)
	}
	match := mediaPartSuffixPattern.FindStringSubmatchIndex(stem)
	if match == nil {
		return stem, 1
	}
	rawNumber := stem[match[4]:match[5]]
	index, err := strconv.Atoi(rawNumber)
	if err != nil || index < 1 {
		return stem, 1
	}
	base := strings.TrimRight(stem[:match[0]], " ._-")
	if base == "" {
		return stem, 1
	}
	return base, index
}

// mediaPartIdentity 是一个媒体文件的多段归组身份。
type mediaPartIdentity struct {
	Group string
	Index int
}

// mediaPartIdentityFor 计算一条媒体行的归组身份。
//
// relativePath 是相对库根的路径（media.relative_path，可能为空）；为空时用
// path 相对 rootPath 推导。目录部分统一转成 "/" 并小写，保证 Windows 盘符 /
// 反斜杠 / 大小写差异不会把同一组拆开。
func mediaPartIdentityFor(mediaPath, rootPath, relativePath string) mediaPartIdentity {
	base, index := SplitMediaPartName(filepath.Base(mediaPath))
	if base == "" {
		return mediaPartIdentity{Index: index}
	}
	dir := ""
	if trimmed := strings.TrimSpace(relativePath); trimmed != "" {
		dir = filepath.Dir(filepath.FromSlash(trimmed))
		if dir == "." {
			dir = ""
		}
	} else if trimmedRoot := strings.TrimSpace(rootPath); trimmedRoot != "" {
		if rel, err := filepath.Rel(filepath.Clean(trimmedRoot), filepath.Clean(mediaPath)); err == nil &&
			rel != "." && !strings.HasPrefix(rel, "..") && !filepath.IsAbs(rel) {
			dir = filepath.Dir(rel)
			if dir == "." {
				dir = ""
			}
		}
	}
	key := strings.Trim(strings.ReplaceAll(dir, "\\", "/"), "/")
	if key != "" {
		key += "/"
	}
	return mediaPartIdentity{
		Group: strings.ToLower(key + base),
		Index: index,
	}
}

// libraryRootForMediaPath 选出这条媒体行所属的库根路径（多根库里选最长的
// 匹配前缀，保证相对路径不串库）。
func libraryRootForMediaPath(lib *model.Library, mediaPath string) string {
	if lib == nil {
		return ""
	}
	cleaned := filepath.Clean(mediaPath)
	best := strings.TrimSpace(lib.Path)
	bestLen := 0
	consider := func(root string) {
		root = strings.TrimSpace(root)
		if root == "" {
			return
		}
		cleanRoot := filepath.Clean(root)
		if !pathHasPrefix(cleaned, cleanRoot) {
			return
		}
		if len(cleanRoot) > bestLen {
			best = cleanRoot
			bestLen = len(cleanRoot)
		}
	}
	consider(lib.Path)
	for i := range lib.Roots {
		consider(lib.Roots[i].Path)
	}
	return best
}

// pathHasPrefix 判断 child 是否落在 parent 目录下（大小写不敏感，路径分隔符
// 两种都认）。
func pathHasPrefix(child, parent string) bool {
	if parent == "" || parent == "." {
		return false
	}
	normChild := strings.ToLower(strings.ReplaceAll(child, "\\", "/"))
	normParent := strings.ToLower(strings.TrimRight(strings.ReplaceAll(parent, "\\", "/"), "/"))
	if normChild == normParent {
		return true
	}
	return strings.HasPrefix(normChild, normParent+"/")
}

// MediaPartUpdate 是「这条行应该被写成这样」的归组结果。
type MediaPartUpdate = repository.MediaPartUpdate

// ComputeMediaPartUpdates 由一批媒体行算出归组结果。
//
// 规则：同组里段号最小的行是主段（不是「段号必须等于 1」—— 只有 cd2 没有
// 主文件时也得有一条主段，否则这部片会从库里消失）。值没变的行不返回，
// 避免每次扫描都写一遍全库。
func ComputeMediaPartUpdates(lib *model.Library, rows []repository.MediaPartRow) []repository.MediaPartUpdate {
	if len(rows) == 0 {
		return nil
	}
	groups := make(map[string]int, len(rows))
	identities := make([]mediaPartIdentity, len(rows))
	for i, row := range rows {
		identity := mediaPartIdentityFor(row.Path, libraryRootForMediaPath(lib, row.Path), row.RelativePath)
		identities[i] = identity
		if identity.Group == "" {
			continue
		}
		if minIndex, ok := groups[identity.Group]; !ok || identity.Index < minIndex {
			groups[identity.Group] = identity.Index
		}
	}
	updates := make([]repository.MediaPartUpdate, 0, len(rows))
	for i, row := range rows {
		identity := identities[i]
		primary := identity.Group == "" || groups[identity.Group] == identity.Index
		if row.PartGroup == identity.Group && row.PartIndex == identity.Index && row.IsPrimary == primary {
			continue
		}
		updates = append(updates, repository.MediaPartUpdate{
			ID:        row.ID,
			PartGroup: identity.Group,
			PartIndex: identity.Index,
			IsPrimary: primary,
		})
	}
	return updates
}

// reconcileMediaParts 重算整个媒体库的归组字段（扫描收尾调用，也就是存量
// 数据的自然回填点）。回填失败只影响「列表里多一条分段」，不会丢条目。
func (s *ScannerService) reconcileMediaParts(ctx context.Context, lib *model.Library) int {
	if s == nil || s.repo == nil || s.repo.Media == nil || lib == nil {
		return 0
	}
	rows, err := s.repo.Media.ListPartRows(ctx, lib.ID)
	if err != nil {
		if s.log != nil {
			s.log.Warn("load media part rows failed", zap.String("library_id", lib.ID), zap.Error(err))
		}
		return 0
	}
	return s.applyMediaPartUpdates(ctx, lib, rows)
}

// reconcileMediaPartsForDirectory 只重算某个目录下的归组字段：增量入库
// （watcher 单文件）不必为了一行去扫全库。
func (s *ScannerService) reconcileMediaPartsForDirectory(ctx context.Context, lib *model.Library, mediaPath string) int {
	if s == nil || s.repo == nil || s.repo.Media == nil || lib == nil || strings.TrimSpace(mediaPath) == "" {
		return 0
	}
	dir := filepath.Dir(filepath.Clean(mediaPath))
	rows, err := s.repo.Media.ListPartRowsInDirectory(ctx, lib.ID, dir)
	if err != nil {
		if s.log != nil {
			s.log.Warn("load media part rows in directory failed", zap.String("dir", dir), zap.Error(err))
		}
		return 0
	}
	return s.applyMediaPartUpdates(ctx, lib, rows)
}

func (s *ScannerService) applyMediaPartUpdates(ctx context.Context, lib *model.Library, rows []repository.MediaPartRow) int {
	updates := ComputeMediaPartUpdates(lib, rows)
	if len(updates) == 0 {
		return 0
	}
	applied, err := s.repo.Media.ApplyPartUpdates(ctx, updates)
	if err != nil {
		if s.log != nil {
			s.log.Warn("apply media part updates failed", zap.String("library_id", lib.ID), zap.Error(err))
		}
		return 0
	}
	return applied
}

// MediaPartView 是详情页「共 N 段」里的一段。
//
// 带上 id 是必须的：前端点某一段要用现有的 /play/:id 播放路由（不改播放器），
// 而播放路由只认 media id。name / path 保留给客户端展示与排错。
type MediaPartView struct {
	ID    string `json:"id"`
	Name  string `json:"name"`
	Path  string `json:"path"`
	Index int    `json:"index"`
}

// MediaParts 返回与当前条目同组的全部分段（按段号升序）。
//
// 只有一条时不返回（前端不显示「共 1 段」这种噪音）。
func (s *MediaService) MediaParts(ctx context.Context, media *model.Media) ([]MediaPartView, error) {
	if s == nil || s.repo == nil || s.repo.Media == nil || media == nil {
		return nil, nil
	}
	group := strings.TrimSpace(media.PartGroup)
	if group == "" {
		return nil, nil
	}
	rows, err := s.repo.Media.ListByPartGroup(ctx, media.LibraryID, group)
	if err != nil {
		return nil, err
	}
	if len(rows) <= 1 {
		return nil, nil
	}
	parts := make([]MediaPartView, 0, len(rows))
	for _, row := range rows {
		parts = append(parts, MediaPartView{
			ID:    row.ID,
			Name:  filepath.Base(row.Path),
			Path:  row.Path,
			Index: row.PartIndex,
		})
	}
	sort.SliceStable(parts, func(i, j int) bool {
		if parts[i].Index != parts[j].Index {
			return parts[i].Index < parts[j].Index
		}
		return parts[i].Name < parts[j].Name
	})
	return parts, nil
}

// applyMediaPartIdentity 在入库时给 media 行写上归组字段。
//
// IsPrimary 一律写 true：单条 upsert 时看不到同组的其它文件，先让它可见，
// 扫描收尾的 reconcileMediaParts 再把真正的非主段置为 false。这样即使归组
// 这一步失败，最坏结果也只是「列表里多一条」，不会「少一条」。
func applyMediaPartIdentity(media *model.Media, lib *model.Library, root *model.LibraryRoot, mediaPath string) {
	if media == nil {
		return
	}
	rootPath := ""
	if root != nil && strings.TrimSpace(root.Path) != "" {
		rootPath = root.Path
	} else if lib != nil {
		rootPath = libraryRootForMediaPath(lib, mediaPath)
	}
	identity := mediaPartIdentityFor(mediaPath, rootPath, media.RelativePath)
	media.PartGroup = identity.Group
	media.PartIndex = identity.Index
	if media.PartIndex < 1 {
		media.PartIndex = 1
	}
	media.IsPrimary = true
}

// MediaPhotoFile 是详情页剧照墙上的一张图（磁盘上的实体文件）。
type MediaPhotoFile struct {
	Name string
	Path string
}

// MediaPhotoFiles 列出一部媒体的剧照：
//
//  1. 同目录 <stem>-fanart.jpg（若有，排最前）；
//  2. 同目录 extrafanart/ 下的 *.jpg，按文件名自然排序（fanart2 在 fanart10 前）。
//
// 目录不存在、没有读权限、没有任何 jpg 都返回空切片而不是错误：剧照是展示
// 增强，缺了不该让详情页 500。
func MediaPhotoFiles(mediaPath string) []MediaPhotoFile {
	path := strings.TrimSpace(mediaPath)
	if path == "" {
		return []MediaPhotoFile{}
	}
	dir := filepath.Dir(filepath.Clean(path))
	stem := filepath.Base(path)
	if ext := filepath.Ext(stem); ext != "" {
		stem = strings.TrimSuffix(stem, ext)
	}
	out := make([]MediaPhotoFile, 0, 8)
	if stem != "" {
		sibling := filepath.Join(dir, stem+"-fanart.jpg")
		if fileExistsRegular(sibling) {
			out = append(out, MediaPhotoFile{Name: filepath.Base(sibling), Path: sibling})
		}
	}
	entries, err := os.ReadDir(filepath.Join(dir, "extrafanart"))
	if err != nil {
		return out
	}
	names := make([]string, 0, len(entries))
	for _, entry := range entries {
		if entry.IsDir() {
			continue
		}
		if !strings.EqualFold(filepath.Ext(entry.Name()), ".jpg") {
			continue
		}
		names = append(names, entry.Name())
	}
	sort.SliceStable(names, func(i, j int) bool { return naturalLess(names[i], names[j]) })
	for _, name := range names {
		full := filepath.Join(dir, "extrafanart", name)
		if !fileExistsRegular(full) {
			continue
		}
		out = append(out, MediaPhotoFile{Name: name, Path: full})
	}
	return out
}

func fileExistsRegular(path string) bool {
	info, err := os.Stat(path)
	return err == nil && info.Mode().IsRegular()
}

// naturalLess 比较两个文件名：数字段按数值比，其余按字节比。
// fanart1 < fanart2 < fanart10（字典序会把 10 排到 2 前面）。
func naturalLess(a, b string) bool {
	ia, ib := 0, 0
	for ia < len(a) && ib < len(b) {
		ca, cb := a[ia], b[ib]
		if isASCIIDigit(ca) && isASCIIDigit(cb) {
			startA, startB := ia, ib
			for ia < len(a) && isASCIIDigit(a[ia]) {
				ia++
			}
			for ib < len(b) && isASCIIDigit(b[ib]) {
				ib++
			}
			numA := strings.TrimLeft(a[startA:ia], "0")
			numB := strings.TrimLeft(b[startB:ib], "0")
			if len(numA) != len(numB) {
				return len(numA) < len(numB)
			}
			if numA != numB {
				return numA < numB
			}
			continue
		}
		if ca != cb {
			return ca < cb
		}
		ia++
		ib++
	}
	return len(a) < len(b)
}

func isASCIIDigit(b byte) bool { return b >= '0' && b <= '9' }
