package service

import (
	"os"
	"path/filepath"
	"testing"
)

// writeThumbFixtureMedia 写一个假的 .strm 媒体文件（内容不被解析，只需存在）。
func writeThumbFixtureMedia(t *testing.T, path string) {
	t.Helper()
	if err := os.MkdirAll(filepath.Dir(path), 0o755); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(path, []byte("http://example.invalid/play"), 0o644); err != nil {
		t.Fatal(err)
	}
}

// 同一部片的多个清晰度版本不是「平铺多部片」：目录级竖版 poster.jpg 必须生效，
// 不能被横版 thumb.jpg 顶替。
//
// 回归引入点 6eda10f：generic 候选按 countMediaFilesInDir > 1 跳过，把
// 「示例影片 - 2160p.strm」「示例影片 - 4k.strm」当成两部不同的片子。
func TestFirstLocalPosterSameFilmMultiVersionKeepsVerticalFolderPoster(t *testing.T) {
	dir := t.TempDir()
	writeThumbFixtureMedia(t, filepath.Join(dir, "示例影片 - 2160p.strm"))
	writeThumbFixtureMedia(t, filepath.Join(dir, "示例影片 - 4k.strm"))
	writePosterJPEG(t, filepath.Join(dir, "poster.jpg"), 800, 1200) // 竖版
	writePosterJPEG(t, filepath.Join(dir, "thumb.jpg"), 1000, 562)  // 横版剧照

	got := firstLocalPoster(filepath.Join(dir, "示例影片 - 2160p.strm"), "")
	if got != filepath.Join(dir, "poster.jpg") {
		t.Fatalf("同片多版本应取竖版 poster.jpg，实际取到 %q", got)
	}
}

// 平铺目录里多部不同作品共用一个目录级 poster.jpg 时仍然跳过 generic 候选，
// 不能把某一部的海报分给同目录的其它片子（6eda10f 的原意，回归修复不许破坏）。
func TestFirstLocalPosterRejectsGenericPosterForMultipleWorksInFlatDir(t *testing.T) {
	dir := t.TempDir()
	writeThumbFixtureMedia(t, filepath.Join(dir, "示例甲.strm"))
	writeThumbFixtureMedia(t, filepath.Join(dir, "示例乙.strm"))
	writePosterJPEG(t, filepath.Join(dir, "poster.jpg"), 800, 1200)

	if got := firstLocalPoster(filepath.Join(dir, "示例甲.strm"), ""); got != "" {
		t.Fatalf("平铺多部片不应共用 poster.jpg，实际取到 %q", got)
	}
	if got := firstLocalPoster(filepath.Join(dir, "示例乙.strm"), ""); got != "" {
		t.Fatalf("平铺多部片不应共用 poster.jpg，实际取到 %q", got)
	}
}

// 目录里本来就没有竖版图时，横版 thumb.jpg 仍要兜底，不能退化成空海报。
func TestFirstLocalPosterKeepsLandscapeThumbFallback(t *testing.T) {
	dir := t.TempDir()
	writeThumbFixtureMedia(t, filepath.Join(dir, "示例影片.strm"))
	writePosterJPEG(t, filepath.Join(dir, "thumb.jpg"), 1000, 562)

	got := firstLocalPoster(filepath.Join(dir, "示例影片.strm"), "")
	if got != filepath.Join(dir, "thumb.jpg") {
		t.Fatalf("无竖版图时应保留横版 thumb 兜底，实际取到 %q", got)
	}
}

// 同片多版本目录里同样保留横版 thumb 兜底。
func TestFirstLocalPosterMultiVersionFilmKeepsLandscapeThumbFallback(t *testing.T) {
	dir := t.TempDir()
	writeThumbFixtureMedia(t, filepath.Join(dir, "示例影片 - 2160p.strm"))
	writeThumbFixtureMedia(t, filepath.Join(dir, "示例影片 - 4k.strm"))
	writePosterJPEG(t, filepath.Join(dir, "thumb.jpg"), 1000, 562)

	got := firstLocalPoster(filepath.Join(dir, "示例影片 - 4k.strm"), "")
	if got != filepath.Join(dir, "thumb.jpg") {
		t.Fatalf("无竖版图时应保留横版 thumb 兜底，实际取到 %q", got)
	}
}

// 显式命名的竖版同名海报优先于目录级 poster.jpg。
func TestFirstLocalPosterPrefersExplicitVerticalSidecarOverFolderPoster(t *testing.T) {
	dir := t.TempDir()
	writeThumbFixtureMedia(t, filepath.Join(dir, "示例影片 - 2160p.strm"))
	sidecar := filepath.Join(dir, "示例影片 - 2160p-poster.jpg")
	writePosterJPEG(t, sidecar, 800, 1200)
	writePosterJPEG(t, filepath.Join(dir, "poster.jpg"), 800, 1200)

	if got := firstLocalPoster(filepath.Join(dir, "示例影片 - 2160p.strm"), ""); got != sidecar {
		t.Fatalf("应优先显式同名竖版海报 %q，实际取到 %q", sidecar, got)
	}
}

// mediaWorkKey 决定「同一部片的多版本」是否折叠，是根因 1 的判据来源。
func TestMediaWorkKeyFoldsVersionsButKeepsDistinctWorks(t *testing.T) {
	sameWork := [][]string{
		{"示例影片 - 2160p.strm", "示例影片 - 4k.strm"},
		{"示例影片.2019.1080p.BluRay.x264.mkv", "示例影片.2019.2160p.WEB-DL.strm"},
		{"X.2022.2160p.strm", "X.2022.4k.strm"},    // 单字母标题走保留全部 token 的兜底键
		{"示例剧 - S01E01.strm", "示例剧 - S01E02.strm"}, // 同一季的多集同属一部剧
		// 分盘标记：同一部片被切成 cd1 / cd2、disc1 / disc2、part1 / pt2、vol1 / vol2
		{"示例影片 -cd1.strm", "示例影片 -cd2.strm"},
		{"示例影片_cd1.strm", "示例影片.cd2.strm"},
		{"示例影片 cd1.strm", "示例影片 CD2.strm"},
		{"示例影片-disc1.strm", "示例影片-disc2.strm"},
		{"示例影片-disk1.strm", "示例影片-disk2.strm"},
		{"示例影片-part1.strm", "示例影片-part2.strm"},
		{"示例影片-pt1.strm", "示例影片-pt2.strm"},
		{"示例影片-vol1.strm", "示例影片-vol2.strm"},
		{"示例影片-volume1.strm", "示例影片-volume2.strm"},
		{"ABCD-1234-cd1.strm", "ABCD-1234-cd2.strm"}, // 作品编号 + 分盘一起出现
	}
	for _, pair := range sameWork {
		a, b := mediaWorkKey(pair[0]), mediaWorkKey(pair[1])
		if a != b {
			t.Fatalf("同片多版本应折叠：%q→%q 与 %q→%q", pair[0], a, pair[1], b)
		}
	}
	distinct := [][2]string{
		{"示例甲.strm", "示例乙.strm"},
		{"系列作品 1.strm", "系列作品 2.strm"},
		{"ABCD-1234.strm", "ABCD-1235.strm"}, // 作品编号里的 cd 不在独立 token 上，不能被剥
		{"SD-123.strm", "SD-124.strm"},
		{"示例影片-cd.strm", "示例影片-cd2.strm"}, // 没有编号的 cd 不是分盘标记
	}
	for _, pair := range distinct {
		a, b := mediaWorkKey(pair[0]), mediaWorkKey(pair[1])
		if a == b {
			t.Fatalf("不同作品不应折叠：%q 与 %q 都归一成 %q", pair[0], pair[1], a)
		}
	}
}

// 分盘标记全被剥空时不能把作品归一成空键。
func TestMediaWorkKeyDiscMarkerNeverEmptiesKey(t *testing.T) {
	if got := mediaWorkKey("CD1.strm"); got == "" {
		t.Fatalf("只剩分盘标记时应回退到剥之前的结果，实际为空")
	}
}

// 同片多版本的目录只算一部作品（根因 1 的直接判据）。
func TestCountMediaWorksInDirFoldsMultiVersionFilm(t *testing.T) {
	dir := t.TempDir()
	writeThumbFixtureMedia(t, filepath.Join(dir, "示例影片 - 2160p.strm"))
	writeThumbFixtureMedia(t, filepath.Join(dir, "示例影片 - 4k.strm"))
	if got := countMediaWorksInDir(dir); got != 1 {
		t.Fatalf("同片多版本应算 1 部，实际 %d", got)
	}

	disc := t.TempDir()
	writeThumbFixtureMedia(t, filepath.Join(disc, "示例影片 -cd1.strm"))
	writeThumbFixtureMedia(t, filepath.Join(disc, "示例影片 -cd2.strm"))
	if got := countMediaWorksInDir(disc); got != 1 {
		t.Fatalf("同片分盘应算 1 部，实际 %d", got)
	}

	flat := t.TempDir()
	writeThumbFixtureMedia(t, filepath.Join(flat, "示例甲.strm"))
	writeThumbFixtureMedia(t, filepath.Join(flat, "示例乙.strm"))
	if got := countMediaWorksInDir(flat); got <= 1 {
		t.Fatalf("平铺多部片应算超过 1 部，实际 %d", got)
	}
}

// 分盘目录（同一部片被切成 cd1 / cd2）：竖版 poster.jpg 必须生效，
// 不能被横版 thumb.jpg 顶替。真实库里的「某作品 CD1/CD2 两个 strm +
// 429x600 竖版 poster.jpg + 横版 thumb.jpg」就属这一类。
func TestFirstLocalPosterDiscPartsKeepVerticalFolderPoster(t *testing.T) {
	dir := t.TempDir()
	writeThumbFixtureMedia(t, filepath.Join(dir, "媒体目录示例 -cd1.strm"))
	writeThumbFixtureMedia(t, filepath.Join(dir, "媒体目录示例 -cd2.strm"))
	writePosterJPEG(t, filepath.Join(dir, "poster.jpg"), 429, 600) // 竖版
	writePosterJPEG(t, filepath.Join(dir, "thumb.jpg"), 1000, 562) // 横版剧照

	got := firstLocalPoster(filepath.Join(dir, "媒体目录示例 -cd1.strm"), "")
	if got != filepath.Join(dir, "poster.jpg") {
		t.Fatalf("分盘目录应取竖版 poster.jpg，实际取到 %q", got)
	}
}
