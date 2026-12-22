package service

import (
	"fmt"
	"image"
	"image/jpeg"
	"os"
	"path/filepath"
	"testing"

	"github.com/truewhile/MeBox/internal/model"
)

// 剧集库里一条 media 是「一集」，它的 PosterURL 是这一集的剧照（横图）。
// 整部剧的封面必须用剧根目录里的竖版海报，不能继承某一集的剧照。
// 下面这些用例锁定「剧根海报」的取值顺序与兜底行为。

// writeCoverTestImage 落一张真实 JPEG，size 决定宽高比（读文件头即可判定竖版）。
func writeCoverTestImage(t *testing.T, path string, width, height int) string {
	t.Helper()
	if err := os.MkdirAll(filepath.Dir(path), 0o750); err != nil {
		t.Fatalf("create image dir: %v", err)
	}
	file, err := os.Create(path)
	if err != nil {
		t.Fatalf("create image %s: %v", path, err)
	}
	img := image.NewRGBA(image.Rect(0, 0, width, height))
	if err := jpeg.Encode(file, img, &jpeg.Options{Quality: 60}); err != nil {
		_ = file.Close()
		t.Fatalf("encode image %s: %v", path, err)
	}
	if err := file.Close(); err != nil {
		t.Fatalf("close image %s: %v", path, err)
	}
	return path
}

// newCoverTestLibrary 建一个剧集类库，Path 指向临时目录下的库根。
func newCoverTestLibrary(t *testing.T, svc *EmbyService, libType string) model.Library {
	t.Helper()
	lib := model.Library{Name: "剧集", Path: filepath.Join(t.TempDir(), "library"), Type: libType, Enabled: true}
	if err := svc.repo.Library.Create(t.Context(), &lib); err != nil {
		t.Fatalf("create library: %v", err)
	}
	return lib
}

// createCoverTestEpisode 造一条分集记录；PosterURL 指向该集的横版剧照文件。
func createCoverTestEpisode(t *testing.T, svc *EmbyService, lib model.Library, mediaPath, posterPath string, season, episode int) model.Media {
	t.Helper()
	media := model.Media{
		Base:       model.Base{ID: fmt.Sprintf("cover-ep-s%02de%02d", season, episode)},
		LibraryID:  lib.ID,
		Title:      "示例番剧",
		Path:       mediaPath,
		PosterURL:  posterPath,
		SeasonNum:  season,
		EpisodeNum: episode,
	}
	if err := svc.repo.DB.Create(&media).Error; err != nil {
		t.Fatalf("create media: %v", err)
	}
	return media
}

// singleSeriesGroup 把成员行分组，断言只有一部剧。
func singleSeriesGroup(t *testing.T, svc *EmbyService, rows []model.Media) embySeriesGroup {
	t.Helper()
	groups := svc.seriesGroupsFromMedia(t.Context(), rows)
	if len(groups) != 1 {
		t.Fatalf("expected 1 series group, got %d", len(groups))
	}
	return groups[0]
}

// TestSeriesGroupPosterPrefersRootPortraitPoster：Season 1 下 5 集、剧根有竖版
// poster.jpg → 分组封面用剧根 poster.jpg，且分集自己的剧照不许被改。
func TestSeriesGroupPosterPrefersRootPortraitPoster(t *testing.T) {
	svc := newTestEmbyService(t)
	lib := newCoverTestLibrary(t, svc, "tv")
	root := filepath.Join(t.TempDir(), "示例番剧 (2024)")
	rootPoster := writeCoverTestImage(t, filepath.Join(root, "poster.jpg"), 1000, 1500)

	rows := make([]model.Media, 0, 5)
	for episode := 1; episode <= 5; episode++ {
		still := writeCoverTestImage(t,
			filepath.Join(root, "Season 1", fmt.Sprintf("示例番剧 - S01E%02d.jpg", episode)), 1920, 1080)
		rows = append(rows, createCoverTestEpisode(t, svc, lib,
			filepath.Join(root, "Season 1", fmt.Sprintf("示例番剧 - S01E%02d.mkv", episode)), still, 1, episode))
	}

	group := singleSeriesGroup(t, svc, rows)
	if group.PosterURL != rootPoster {
		t.Fatalf("series poster = %q, want root portrait poster %q", group.PosterURL, rootPoster)
	}
	for _, episode := range group.Episodes {
		if episode.PosterURL == rootPoster {
			t.Fatalf("episode %s poster must stay its own still, got %q", episode.ID, episode.PosterURL)
		}
	}
}

// TestSeriesGroupPosterFallsBackToSeasonPoster：剧根没有 poster.jpg，只有
// seasonNN-poster.jpg → 用编号最小的那张。
func TestSeriesGroupPosterFallsBackToSeasonPoster(t *testing.T) {
	svc := newTestEmbyService(t)
	lib := newCoverTestLibrary(t, svc, "anime")
	root := filepath.Join(t.TempDir(), "另一部剧 (2023)")
	seasonPoster := writeCoverTestImage(t, filepath.Join(root, "season01-poster.jpg"), 1000, 1400)
	_ = writeCoverTestImage(t, filepath.Join(root, "season02-poster.jpg"), 1000, 1400)

	rows := make([]model.Media, 0, 2)
	for _, season := range []int{1, 2} {
		for episode := 1; episode <= 2; episode++ {
			still := writeCoverTestImage(t,
				filepath.Join(root, fmt.Sprintf("Season %d", season), fmt.Sprintf("另一部剧 - S%02dE%02d.jpg", season, episode)), 1920, 1080)
			rows = append(rows, createCoverTestEpisode(t, svc, lib,
				filepath.Join(root, fmt.Sprintf("Season %d", season), fmt.Sprintf("另一部剧 - S%02dE%02d.mkv", season, episode)), still, season, episode))
		}
	}

	group := singleSeriesGroup(t, svc, rows)
	if group.PosterURL != seasonPoster {
		t.Fatalf("series poster = %q, want smallest season poster %q", group.PosterURL, seasonPoster)
	}
}

// TestSeriesGroupPosterSkipsLandscapeSeasonPoster：编号最小的整季海报是横图，
// 跳过它用下一张竖版。
func TestSeriesGroupPosterSkipsLandscapeSeasonPoster(t *testing.T) {
	svc := newTestEmbyService(t)
	lib := newCoverTestLibrary(t, svc, "tv")
	root := filepath.Join(t.TempDir(), "示例剧 (2010)")
	_ = writeCoverTestImage(t, filepath.Join(root, "season01-poster.jpg"), 1920, 1080)
	seasonPoster := writeCoverTestImage(t, filepath.Join(root, "season02-poster.jpg"), 1000, 1400)

	still := writeCoverTestImage(t, filepath.Join(root, "Season 1", "示例剧 - S01E01.jpg"), 1920, 1080)
	rows := []model.Media{createCoverTestEpisode(t, svc, lib,
		filepath.Join(root, "Season 1", "示例剧 - S01E01.mkv"), still, 1, 1)}

	group := singleSeriesGroup(t, svc, rows)
	if group.PosterURL != seasonPoster {
		t.Fatalf("series poster = %q, want portrait season poster %q", group.PosterURL, seasonPoster)
	}
}

// TestSeriesGroupPosterFallsBackToMemberStill：剧根完全没图 → 兜底继承成员
// PosterURL（不能变成空）。
func TestSeriesGroupPosterFallsBackToMemberStill(t *testing.T) {
	svc := newTestEmbyService(t)
	lib := newCoverTestLibrary(t, svc, "tv")
	root := filepath.Join(t.TempDir(), "示例剧二 (2024)")

	firstStill := writeCoverTestImage(t, filepath.Join(root, "Season 1", "示例剧二 - S01E01.jpg"), 1920, 1080)
	rows := []model.Media{
		createCoverTestEpisode(t, svc, lib, filepath.Join(root, "Season 1", "示例剧二 - S01E01.mkv"), firstStill, 1, 1),
	}
	rows = append(rows, createCoverTestEpisode(t, svc, lib, filepath.Join(root, "Season 1", "示例剧二 - S01E02.mkv"),
		writeCoverTestImage(t, filepath.Join(root, "Season 1", "示例剧二 - S01E02.jpg"), 1920, 1080), 1, 2))

	group := singleSeriesGroup(t, svc, rows)
	if group.PosterURL == "" {
		t.Fatalf("series poster must fall back to a member poster, got empty")
	}
	if group.PosterURL != firstStill {
		t.Fatalf("series poster = %q, want member still %q", group.PosterURL, firstStill)
	}
}

// TestSeriesGroupPosterSkipsLandscapeRootPoster：剧根 poster.jpg 是横图 →
// 不采用，走成员 PosterURL 兜底。
func TestSeriesGroupPosterSkipsLandscapeRootPoster(t *testing.T) {
	svc := newTestEmbyService(t)
	lib := newCoverTestLibrary(t, svc, "tv")
	root := filepath.Join(t.TempDir(), "示例剧三 (2019)")
	landscape := writeCoverTestImage(t, filepath.Join(root, "poster.jpg"), 1920, 1080)

	still := writeCoverTestImage(t, filepath.Join(root, "Season 1", "示例剧三 - S01E01.jpg"), 1920, 1080)
	rows := []model.Media{createCoverTestEpisode(t, svc, lib,
		filepath.Join(root, "Season 1", "示例剧三 - S01E01.mkv"), still, 1, 1)}

	group := singleSeriesGroup(t, svc, rows)
	if group.PosterURL == landscape {
		t.Fatalf("landscape root poster must not be used as series cover")
	}
	if group.PosterURL != still {
		t.Fatalf("series poster = %q, want member still %q", group.PosterURL, still)
	}
}

// TestSeriesGroupPosterUsesMediaDirectoryForFlatLayout：没有 Season 子目录，
// 媒体直接放在剧根下 → 剧根 = 媒体所在目录，能取到该目录的 poster.jpg。
func TestSeriesGroupPosterUsesMediaDirectoryForFlatLayout(t *testing.T) {
	svc := newTestEmbyService(t)
	lib := newCoverTestLibrary(t, svc, "anime")
	root := filepath.Join(t.TempDir(), "示例番剧二 (2020)")
	rootPoster := writeCoverTestImage(t, filepath.Join(root, "poster.jpg"), 1000, 1500)

	still := writeCoverTestImage(t, filepath.Join(root, "示例番剧二 - S01E01.jpg"), 1920, 1080)
	rows := []model.Media{createCoverTestEpisode(t, svc, lib,
		filepath.Join(root, "示例番剧二 - S01E01.mkv"), still, 1, 1)}

	group := singleSeriesGroup(t, svc, rows)
	if group.PosterURL != rootPoster {
		t.Fatalf("series poster = %q, want flat-layout root poster %q", group.PosterURL, rootPoster)
	}
}

// TestSeriesRootDirDetectsSeasonFolders：分集子目录的上一层才是剧根；平铺结构
// 下剧根本身就是媒体所在目录；空路径返回空。
func TestSeriesRootDirDetectsSeasonFolders(t *testing.T) {
	root := filepath.Join(t.TempDir(), "库", "示例番剧 (2024)")
	for _, name := range []string{"Season 1", "Season 02", "S01", "Season 0", "Specials", "特别篇", "SP"} {
		mediaPath := filepath.Join(root, name, "示例番剧 - E01.mkv")
		if got := seriesRootDir(mediaPath); got != root {
			t.Fatalf("seriesRootDir(%q) = %q, want %q", mediaPath, got, root)
		}
	}
	flat := filepath.Join(root, "示例番剧 - E01.mkv")
	if got := seriesRootDir(flat); got != root {
		t.Fatalf("seriesRootDir(%q) = %q, want flat root %q", flat, got, root)
	}
	if got := seriesRootDir("  "); got != "" {
		t.Fatalf("seriesRootDir(blank) = %q, want empty", got)
	}
}

// TestEpisodeLibraryCoverPrefersRootPortraitPoster：剧集类库的库封面优先用
// 库内剧根的竖版海报，而不是成员行的横版剧照。
func TestEpisodeLibraryCoverPrefersRootPortraitPoster(t *testing.T) {
	svc := newTestEmbyService(t)
	lib := newCoverTestLibrary(t, svc, "tv")
	root := filepath.Join(t.TempDir(), "示例番剧三 (2022)")
	rootPoster := writeCoverTestImage(t, filepath.Join(root, "poster.jpg"), 1000, 1500)

	still := writeCoverTestImage(t, filepath.Join(root, "Season 1", "示例番剧三 - S01E01.jpg"), 1920, 1080)
	rows := []model.Media{createCoverTestEpisode(t, svc, lib,
		filepath.Join(root, "Season 1", "示例番剧三 - S01E01.mkv"), still, 1, 1)}
	_ = rows

	cover, err := svc.ImageURL(t.Context(), lib.ID, "Primary")
	if err != nil {
		t.Fatalf("library primary image: %v", err)
	}
	if cover != rootPoster {
		t.Fatalf("library cover = %q, want root portrait poster %q", cover, rootPoster)
	}
}
