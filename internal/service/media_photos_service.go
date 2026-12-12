// Package service — 剧照墙的磁盘读取。
//
// 详情页的剧照来自媒体文件同目录的约定布局：
//
//  1. <stem>-fanart.jpg（若有，排最前）；
//  2. extrafanart/ 下的 *.jpg，按文件名自然排序（fanart2 在 fanart10 前）。
//
// 这里只负责「把磁盘上的文件列出来」，取字节由 handler 层按下标流式返回，
// 两者都刻意不碰数据库，也不依赖媒体模型里的任何字段。
package service

import (
	"os"
	"path/filepath"
	"sort"
	"strconv"
	"strings"
)

// MediaPhotoFile 是详情页剧照墙上的一张图（磁盘上的实体文件）。
type MediaPhotoFile struct {
	Name    string
	Path    string
	Version string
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
			out = append(out, MediaPhotoFile{Name: filepath.Base(sibling), Path: sibling, Version: mediaPhotoVersion(sibling)})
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
		out = append(out, MediaPhotoFile{Name: name, Path: full, Version: mediaPhotoVersion(full)})
	}
	return out
}

// mediaPhotoVersion 用文件大小 + 修改时间给前端做缓存版本号；文件替换/新增后
// URL 会变化，不会继续吃 30 天 immutable 缓存。
func mediaPhotoVersion(path string) string {
	info, err := os.Stat(path)
	if err != nil || !info.Mode().IsRegular() {
		return ""
	}
	return strconv.FormatInt(info.Size(), 10) + "-" + strconv.FormatInt(info.ModTime().UnixNano(), 10)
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
