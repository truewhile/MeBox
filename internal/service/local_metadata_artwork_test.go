package service

import (
	"image"
	"image/jpeg"
	"os"
	"path/filepath"
	"testing"
)

// writePosterJPEG 写一张纯色 JPEG，用于 artwork 判定测试。
func writePosterJPEG(t *testing.T, path string, w, h int) {
	t.Helper()
	if err := os.MkdirAll(filepath.Dir(path), 0o755); err != nil {
		t.Fatal(err)
	}
	f, err := os.Create(path)
	if err != nil {
		t.Fatal(err)
	}
	defer f.Close()
	img := image.NewRGBA(image.Rect(0, 0, w, h))
	if err := jpeg.Encode(f, img, &jpeg.Options{Quality: 40}); err != nil {
		t.Fatal(err)
	}
}

// 平铺目录里每个视频都有自己的横版 <stem>-poster.jpg 时，必须用各自的图，
// 不能被目录级 poster.jpg 覆盖（手机端 96 条共用一张的根因）。
func TestFirstLocalPosterPrefersExplicitSidecarOverSharedFolderPoster(t *testing.T) {
	dir := t.TempDir()
	a := filepath.Join(dir, "a.strm")
	b := filepath.Join(dir, "b.strm")
	for _, p := range []string{a, b} {
		if err := os.WriteFile(p, []byte("http://example/play"), 0o644); err != nil {
			t.Fatal(err)
		}
	}
	writePosterJPEG(t, filepath.Join(dir, "a-poster.jpg"), 1920, 1080)
	writePosterJPEG(t, filepath.Join(dir, "b-poster.jpg"), 1280, 720)
	writePosterJPEG(t, filepath.Join(dir, "poster.jpg"), 1000, 1500)

	if got := firstLocalPoster(a, ""); got != filepath.Join(dir, "a-poster.jpg") {
		t.Fatalf("a 取到 %q，应为自己的 a-poster.jpg", got)
	}
	if got := firstLocalPoster(b, ""); got != filepath.Join(dir, "b-poster.jpg") {
		t.Fatalf("b 取到 %q，应为自己的 b-poster.jpg", got)
	}
}

// 平铺目录里没有同名海报时，目录级 poster.jpg 不能分给多个视频。
func TestFirstLocalPosterRejectsSharedGenericPosterInFlatDir(t *testing.T) {
	dir := t.TempDir()
	names := []string{"a.strm", "b.strm", "c.strm"}
	for _, n := range names {
		if err := os.WriteFile(filepath.Join(dir, n), []byte("http://example/play"), 0o644); err != nil {
			t.Fatal(err)
		}
	}
	writePosterJPEG(t, filepath.Join(dir, "poster.jpg"), 1000, 1500)

	if got := firstLocalPoster(filepath.Join(dir, "a.strm"), ""); got != "" {
		t.Fatalf("平铺目录不应共用 poster.jpg，实际取到 %q", got)
	}
}

// 剧集结构：剧根目录的 poster.jpg 仍然生效（媒体在 Season 子目录里）。
func TestFirstLocalPosterKeepsShowLevelPoster(t *testing.T) {
	root := t.TempDir()
	showDir := filepath.Join(root, "大秦帝国 (2009)")
	seasonDir := filepath.Join(showDir, "Season 01")
	episode := filepath.Join(seasonDir, "大秦帝国.S01E01.mkv")
	if err := os.MkdirAll(seasonDir, 0o755); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(episode, []byte("x"), 0o644); err != nil {
		t.Fatal(err)
	}
	writePosterJPEG(t, filepath.Join(showDir, "poster.jpg"), 1000, 1500)

	if got := firstLocalPoster(episode, showDir); got != filepath.Join(showDir, "poster.jpg") {
		t.Fatalf("剧集应取剧根海报，实际 %q", got)
	}
}

// 单文件目录允许用通用 poster.jpg（目录里只有一条片子，归属明确）。
func TestFirstLocalPosterAllowsGenericPosterForSingleFileDir(t *testing.T) {
	dir := t.TempDir()
	media := filepath.Join(dir, "only.mkv")
	if err := os.WriteFile(media, []byte("x"), 0o644); err != nil {
		t.Fatal(err)
	}
	writePosterJPEG(t, filepath.Join(dir, "poster.jpg"), 1000, 1500)

	if got := firstLocalPoster(media, ""); got != filepath.Join(dir, "poster.jpg") {
		t.Fatalf("单文件目录应取 poster.jpg，实际 %q", got)
	}
}

// 1x1 占位图即使同名也不能当海报。
func TestFirstLocalPosterSkipsPlaceholderSidecar(t *testing.T) {
	dir := t.TempDir()
	media := filepath.Join(dir, "a.strm")
	if err := os.WriteFile(media, []byte("http://example/play"), 0o644); err != nil {
		t.Fatal(err)
	}
	writePosterJPEG(t, filepath.Join(dir, "a-poster.jpg"), 1, 1)
	writePosterJPEG(t, filepath.Join(dir, "poster.jpg"), 1000, 1500)

	if got := firstLocalPoster(media, ""); got != filepath.Join(dir, "poster.jpg") {
		t.Fatalf("1x1 占位图应被跳过，实际取到 %q", got)
	}
}

// 横版同名海报是合法的显式海报，不能被竖图过滤丢掉。
func TestFirstLocalPosterAcceptsLandscapeExplicitPoster(t *testing.T) {
	dir := t.TempDir()
	media := filepath.Join(dir, "a.strm")
	if err := os.WriteFile(media, []byte("http://example/play"), 0o644); err != nil {
		t.Fatal(err)
	}
	writePosterJPEG(t, filepath.Join(dir, "a-poster.jpg"), 3840, 2160)

	if got := firstLocalPoster(media, ""); got != filepath.Join(dir, "a-poster.jpg") {
		t.Fatalf("横版同名海报应被接受，实际 %q", got)
	}
}

// 媒体目录里的同名海报优先于剧根目录的 poster.jpg：
// 单集自带 <stem>-poster.jpg 时应该用它，而不是上一层剧海报。
func TestFirstLocalPosterPrefersSidecarInMediaDirOverShowLevelPoster(t *testing.T) {
	root := t.TempDir()
	show := filepath.Join(root, "Show (2020)")
	season := filepath.Join(show, "Season 01")
	episode := filepath.Join(season, "Show - S01E01.strm")
	if err := os.MkdirAll(season, 0o755); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(episode, []byte("http://example/play"), 0o644); err != nil {
		t.Fatal(err)
	}
	writePosterJPEG(t, filepath.Join(show, "poster.jpg"), 1000, 1500)
	sidecar := filepath.Join(season, "Show - S01E01-poster.jpg")
	writePosterJPEG(t, sidecar, 1920, 1080)

	if got := firstLocalPoster(episode, show); got != sidecar {
		t.Fatalf("取到 %q，应为媒体目录的 %q", got, sidecar)
	}
}
