package service

import (
	"path/filepath"
	"strings"
)

// mediaSidecarBase 返回媒体文件用于配对 NFO/海报/字幕等元数据的共享基名。
// 同片多版本（含 keep_ext 的 name.mkv.strm / name.mp4.strm）应落到同一词干，
// 从而忽略中间的视频扩展，按「同一影片」匹配边车文件。
//
//	movie.mkv            → movie
//	movie.strm           → movie
//	movie.mkv.strm       → movie
//	Show.S01E01.mp4.strm → Show.S01E01
func mediaSidecarBase(mediaPath string) string {
	clean := strings.ReplaceAll(strings.TrimSpace(mediaPath), "\\", "/")
	if clean == "" {
		return ""
	}
	return mediaFileStem(filepath.Base(clean))
}

// mediaFileStem 去掉最终扩展名；若为 .strm 且前一层是视频扩展，再剥一层。
// 返回的词干已修掉首尾空白，供标题解析等"与文件系统无关"的调用方使用。
func mediaFileStem(name string) string {
	return strings.TrimSpace(mediaFileStemKeepSpace(name))
}

// mediaFileStemKeepSpace 的剥扩展规则与 mediaFileStem 完全一致，只是不修词干尾部
// 空白：真实库里存在「<片名> .strm」这种扩展名前带空格的命名，磁盘上的边车是
// 「<片名> -poster.jpg」。若在这里把空格修掉，拼出来的候选名会比磁盘文件名少一个
// 空格，同名海报 / NFO / 字幕就永远匹配不上。
//
//	movie.mkv            → movie
//	movie.strm           → movie
//	movie.mkv.strm       → movie
//	Show.S01E01.mp4.strm → Show.S01E01
//	DAD-003-EP19_U3C3 .strm → "DAD-003-EP19_U3C3 "（保留尾部空格）
func mediaFileStemKeepSpace(name string) string {
	// 文件名整体首尾的空白没有语义，先修掉；要保留的是扩展名前面那个空格。
	name = strings.TrimSpace(name)
	if name == "" || name == "." {
		return ""
	}
	ext := filepath.Ext(name)
	stem := strings.TrimSuffix(name, ext)
	if strings.EqualFold(ext, ".strm") {
		if second := strings.ToLower(filepath.Ext(stem)); second != "" {
			if _, ok := videoExtensions[second]; ok && second != ".strm" {
				stem = strings.TrimSuffix(stem, filepath.Ext(stem))
			}
		}
	}
	return stem
}

// mediaSidecarBaseVariants 返回匹配用的基名候选，顺序即优先级：
//  1. 共享词干（原样，保留扩展名前那个空格）
//  2. 保留单层剥扩展的原样写法（兼容 name.mkv.nfo / name.mkv-poster.jpg）
//  3. 上面两条去空格的写法（兼容历史上本来就不带空格的命名）
func mediaSidecarBaseVariants(mediaPath string) []string {
	clean := strings.ReplaceAll(strings.TrimSpace(mediaPath), "\\", "/")
	base := filepath.Base(clean)
	if base == "" || base == "." {
		return nil
	}
	rawStem := mediaFileStemKeepSpace(base)
	rawSingle := strings.TrimSuffix(base, filepath.Ext(base))
	out := make([]string, 0, 4)
	seen := map[string]struct{}{}
	for _, item := range []string{rawStem, rawSingle, strings.TrimSpace(rawStem), strings.TrimSpace(rawSingle)} {
		if item == "" || item == "." {
			continue
		}
		key := strings.ToLower(item)
		if _, ok := seen[key]; ok {
			continue
		}
		seen[key] = struct{}{}
		out = append(out, item)
	}
	return out
}
