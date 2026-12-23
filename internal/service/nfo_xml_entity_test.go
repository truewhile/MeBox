package service

import (
	"image"
	"image/color"
	"image/png"
	"os"
	"path/filepath"
	"strings"
	"testing"
)

// writeTestPoster 生成一张指定尺寸的 PNG，用于海报候选测试。
func writeTestPoster(t *testing.T, path string, w, h int) string {
	t.Helper()
	if err := os.MkdirAll(filepath.Dir(path), 0o755); err != nil {
		t.Fatal(err)
	}
	img := image.NewRGBA(image.Rect(0, 0, w, h))
	for y := 0; y < h; y++ {
		for x := 0; x < w; x++ {
			img.Set(x, y, color.RGBA{R: 30, G: 90, B: 200, A: 255})
		}
	}
	f, err := os.Create(path)
	if err != nil {
		t.Fatal(err)
	}
	defer f.Close()
	if err := png.Encode(f, img); err != nil {
		t.Fatal(err)
	}
	return path
}

// TestSanitizeBareAmpersands 锁住「只补裸 &、不动已有实体」。
func TestSanitizeBareAmpersands(t *testing.T) {
	cases := []struct{ in, want string }{
		{"?resize=1557%2C720&ssl=1", "?resize=1557%2C720&amp;ssl=1"},
		{"a&b", "a&amp;b"},
		{"&", "&amp;"},
		{"&amp;", "&amp;"},
		{"&lt;&gt;&quot;&apos;", "&lt;&gt;&quot;&apos;"},
		{"&#38;", "&#38;"},
		{"&#x26;", "&#x26;"},
		{"&#X1F600;", "&#X1F600;"},
		{"x&amp;y&z", "x&amp;y&amp;z"},
		{"<title>示例</title>", "<title>示例</title>"},
	}
	for _, c := range cases {
		got := string(sanitizeBareAmpersands([]byte(c.in)))
		if got != c.want {
			t.Errorf("sanitizeBareAmpersands(%q) = %q, want %q", c.in, got, c.want)
		}
	}
}

// TestDecodePartialNFOAcceptsBareAmpersand 是回归用例。
//
// 真实样本：刮削器把带 & 的 URL 直接写进 <cover>，
// 旧实现整份 NFO 解析失败 → 这条媒体丢掉标题与本地海报
// （2026-12-23 实测 84 个目录受影响，封面全空）。
// 清洗后重试应当能正常解析出 title / plot。
func TestDecodePartialNFOAcceptsBareAmpersand(t *testing.T) {
	body := []byte(`<?xml version="1.0" encoding="UTF-8" standalone="yes"?>
<movie>
  <title>示例标题</title>
  <plot>示例简介</plot>
  <cover>https://example.com/a.jpg?resize=1557%2C720&ssl=1</cover>
  <poster>https://example.com/p.jpg?w=300&h=400</poster>
</movie>`)

	doc, partial, err := decodePartialNFO(body)
	if err != nil {
		t.Fatalf("带裸 & 的 NFO 应当被容错解析，实际报错: %v", err)
	}
	if partial {
		t.Errorf("这里应当视为完整解析，partial=%v", partial)
	}
	if doc.Title != "示例标题" {
		t.Errorf("Title = %q, want 示例标题", doc.Title)
	}
	if doc.Plot != "示例简介" {
		t.Errorf("Plot = %q, want 示例简介", doc.Plot)
	}
	if !strings.Contains(doc.Poster, "&h=400") {
		t.Errorf("Poster 值被破坏: %q", doc.Poster)
	}
}

// TestDecodePartialNFOStillRejectsRealGarbage 保证容错没放太宽：
// 真正坏掉的内容仍然报错，不会被当成可用 NFO。
func TestDecodePartialNFOStillRejectsRealGarbage(t *testing.T) {
	body := []byte(`<<<not xml at all>>>`)
	if _, _, err := decodePartialNFO(body); err == nil {
		t.Fatal("完全不是 XML 的内容应当报错")
	}
}

// TestReadLocalMetadataFallsBackToArtworkOnBrokenNFO 端到端：
// NFO 无法修复时，仍然要从同目录找回海报，而不是让整条媒体变空。
func TestReadLocalMetadataFallsBackToArtworkOnBrokenNFO(t *testing.T) {
	dir := t.TempDir()
	media := filepath.Join(dir, "示例影片 (2024).strm")
	if err := os.WriteFile(media, []byte("http://example.com/x.mp4\n"), 0o644); err != nil {
		t.Fatal(err)
	}
	// & 也救不回来的坏 NFO
	if err := os.WriteFile(filepath.Join(dir, "示例影片 (2024).nfo"),
		[]byte(`<<<not xml at all>>>`), 0o644); err != nil {
		t.Fatal(err)
	}
	poster := writeTestPoster(t, filepath.Join(dir, "poster.jpg"), 900, 1300)

	meta, err := ReadLocalMetadata(media, dir, false)
	if err != nil {
		t.Fatalf("坏 NFO 不应让读取失败: %v", err)
	}
	if meta == nil {
		t.Fatal("meta 为 nil，本地海报没有回退成功")
	}
	if meta.PosterURL != poster {
		t.Errorf("PosterURL = %q, want %q", meta.PosterURL, poster)
	}
}
