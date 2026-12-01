package service

// 回归测试：魔数校验必须拦住 HTML 错误页，同时不能误杀真实元数据
// （CDN 转码的 WebP、Kodi 世代 <!DOCTYPE tvshow> 开头的 nfo 等）。

import (
	"strings"
	"testing"
)

func TestMetaMagicMatches(t *testing.T) {
	htmlPage := []byte("<!doctype html><html><head><title>OpenList</title></head><body>spa</body></html>")
	// 错误页可能很长，标题在 12 字节之后；校验窗口必须够大。
	bigErrorPage := append([]byte("<html><head><meta charset=\"utf-8\">"), []byte(strings.Repeat(" ", 200))...)
	bigErrorPage = append(bigErrorPage, []byte("<title>Internal Server Error</title></head></html>")...)

	jpeg := []byte{0xFF, 0xD8, 0xFF, 0xE0, 0x00, 0x10, 0x4A, 0x46, 0x49, 0x46, 0x00, 0x01}
	webp := []byte("RIFF\x00\x00\x00\x00WEBPVP8 ")
	png := []byte{0x89, 'P', 'N', 'G', 0x0D, 0x0A, 0x1A, 0x0A, 0, 0, 0, 0}
	avif := []byte("\x00\x00\x00\x1cftypavif\x00\x00\x00\x00")

	cases := []struct {
		name   string
		head   []byte
		target string
		want   bool
	}{
		{"jpeg + .jpg", jpeg, "poster.jpg", true},
		{"webp 内容 + .jpg（CDN 转码）", webp, "poster.jpg", true},
		{"avif 内容 + .jpg", avif, "poster.jpg", true},
		{"png + .png", png, "fanart.png", true},
		{"HTML + .jpg", htmlPage, "poster.jpg", false},
		{"HTML + .nfo", htmlPage, "movie.nfo", false},
		{"长 HTML 错误页 + .jpg", bigErrorPage, "poster.jpg", false},
		{"Kodi nfo 的 DOCTYPE 开头", []byte(`<!DOCTYPE tvshow SYSTEM "nfo.dtd"><tvshow><title>x</title></tvshow>`), "tvshow.nfo", true},
		{"<movie> 开头的 nfo", []byte(`<movie><title>x</title></movie>`), "movie.nfo", true},
		{"ass 字幕", []byte("[Script Info]\nTitle: x\n"), "sub.ass", true},
		{"srt 字幕", []byte("1\n00:00:01,000 --> 00:00:02,000\nhi\n"), "sub.srt", true},
		{"空内容", nil, "poster.jpg", false},
		{"无扩展名但非 HTML", []byte("plain text body"), "fanart", true},
	}

	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			if got := metaMagicMatches(tc.head, tc.target); got != tc.want {
				t.Fatalf("metaMagicMatches()=%v，期望 %v", got, tc.want)
			}
		})
	}
}

func TestSniffImage(t *testing.T) {
	if sniffImage([]byte("not an image")) != "" {
		t.Errorf("非图片应返回空")
	}
	if sniffImage([]byte{0xFF, 0xD8, 0xFF, 0x00}) != "jpeg" {
		t.Errorf("JPEG 识别失败")
	}
}
