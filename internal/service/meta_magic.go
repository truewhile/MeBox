package service

import (
	"path/filepath"
	"strings"
)

// metaMagicMatches 按目标扩展名校验元数据文件头，防止 HTML 错误页被当成图片/NFO 落盘。
func metaMagicMatches(head []byte, target string) bool {
	if len(head) == 0 {
		return false
	}
	ext := strings.ToLower(filepath.Ext(target))
	has := func(p ...byte) bool {
		if len(head) < len(p) {
			return false
		}
		for i := range p {
			if head[i] != p[i] {
				return false
			}
		}
		return true
	}
	text := strings.ToLower(string(head))
	htmlLike := strings.HasPrefix(strings.TrimSpace(text), "<!doctype") ||
		strings.HasPrefix(strings.TrimSpace(text), "<html") ||
		strings.Contains(text, "internal server error")
	switch ext {
	case ".jpg", ".jpeg":
		return has(0xFF, 0xD8, 0xFF)
	case ".png":
		return has(0x89, 0x50, 0x4E, 0x47)
	case ".gif":
		return has(0x47, 0x49, 0x46, 0x38)
	case ".webp":
		return has(0x52, 0x49, 0x46, 0x46)
	case ".nfo", ".xml":
		return !htmlLike
	case ".srt", ".ass", ".ssa", ".vtt", ".txt":
		return !htmlLike
	default:
		return !htmlLike
	}
}
