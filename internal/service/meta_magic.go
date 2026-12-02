package service

// metaMagicMatches 判断下载到的内容与目标扩展名是否相符。
//
// 目的只有一个：拦住「HTTP 200 但内容其实是上游错误页（HTML）」被当作图片 / nfo 落盘。
// 因此判定必须**宽**——宁可放行未知格式，也不能误杀真实元数据：
//   - CDN 可能把 .jpg 按 Accept 协商转成 WebP / AVIF（Cloudflare Polish 等），扩展名不变；
//   - Kodi 世代的 nfo 合法开头是 `<!DOCTYPE tvshow SYSTEM "nfo.dtd">`；
//   - 图片类只要求「确实是某种图片」，不要求与扩展名严格一致。

import (
	"bytes"
	"path/filepath"
	"strings"
)

// metaMagicMatches 按目标扩展名判断内容是否可以落盘。
func metaMagicMatches(head []byte, target string) bool {
	if len(head) == 0 {
		return false
	}
	// 与扩展名无关：只要像 HTML 错误页就不许落盘。
	if htmlErrorPage(head) {
		return false
	}
	ext := strings.ToLower(filepath.Ext(target))
	switch ext {
	case ".jpg", ".jpeg", ".png", ".gif", ".webp", ".bmp", ".img":
		return sniffImage(head) != ""
	default:
		// nfo / xml / srt / ass / txt / 无扩展名：只挡错误页（上面已判），不限制格式。
		return true
	}
}

// htmlErrorPage 判断开头是否是 HTML 错误页。
func htmlErrorPage(head []byte) bool {
	s := strings.ToLower(string(head))
	s = strings.TrimPrefix(s, "\ufeff")
	s = strings.TrimLeft(s, " \t\r\n")
	return strings.HasPrefix(s, "<!doctype html") ||
		strings.HasPrefix(s, "<html") ||
		strings.Contains(s, "<title>internal server error") ||
		strings.Contains(s, "<title>404")
}

// sniffImage 按文件头识别常见图片类型，识别不出返回空串。
func sniffImage(b []byte) string {
	switch {
	case bytes.HasPrefix(b, []byte{0xFF, 0xD8, 0xFF}):
		return "jpeg"
	case bytes.HasPrefix(b, []byte{0x89, 'P', 'N', 'G'}):
		return "png"
	case bytes.HasPrefix(b, []byte("GIF8")):
		return "gif"
	case len(b) >= 12 && string(b[4:8]) == "ftyp":
		return "ftyp" // AVIF / HEIC / MIF1
	case len(b) >= 12 && string(b[:4]) == "RIFF" && string(b[8:12]) == "WEBP":
		return "webp"
	case bytes.HasPrefix(b, []byte("BM")):
		return "bmp"
	}
	return ""
}
