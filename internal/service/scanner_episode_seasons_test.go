package service

import (
	"path/filepath"
	"testing"

	"github.com/truewhile/MeBox/internal/model"
)

// TestReconcileEpisodeSeasonsFixesDriftedSeason 守住「文件名 S01、库里 season 3」
// 这种远端季划分写偏的数据：扫描收尾必须按路径回正。
func TestReconcileEpisodeSeasonsFixesDriftedSeason(t *testing.T) {
	sc, repos := newScannerTestEnv(t)
	root := t.TempDir()
	lib := model.Library{Name: "剧集", Path: root, Type: "anime", Enabled: true}
	if err := repos.Library.Create(t.Context(), &lib); err != nil {
		t.Fatal(err)
	}

	drifted := filepath.Join(root, "示例番剧 (2023)", "Season 1", "示例番剧 - S01E93 - 第 93 集.strm")
	sameSeason := filepath.Join(root, "示例番剧 (2023)", "Season 1", "示例番剧 - S01E76 - 第 76 集.strm")
	multiSeason := filepath.Join(root, "另一部剧 (2022)", "Season 4", "另一部剧 - S04E01 - 第 1 集.strm")
	noSeasonInfo := filepath.Join(root, "无季目录剧", "第 5 集.strm")

	rows := []model.Media{
		{Base: model.Base{ID: "drifted"}, LibraryID: lib.ID, Title: "示例番剧", Path: drifted, SeasonNum: 3, EpisodeNum: 93},
		{Base: model.Base{ID: "same"}, LibraryID: lib.ID, Title: "示例番剧", Path: sameSeason, SeasonNum: 1, EpisodeNum: 76},
		{Base: model.Base{ID: "multi"}, LibraryID: lib.ID, Title: "另一部剧", Path: multiSeason, SeasonNum: 4, EpisodeNum: 1},
		{Base: model.Base{ID: "noseason"}, LibraryID: lib.ID, Title: "无季目录剧", Path: noSeasonInfo, SeasonNum: 2, EpisodeNum: 5},
	}
	for i := range rows {
		if err := repos.DB.Create(&rows[i]).Error; err != nil {
			t.Fatalf("create media: %v", err)
		}
	}

	if got := sc.reconcileEpisodeSeasons(t.Context(), &lib); got != 1 {
		t.Fatalf("changed = %d, want 1", got)
	}

	assertSeason := func(id string, want int) {
		t.Helper()
		var m model.Media
		if err := repos.DB.First(&m, "id = ?", id).Error; err != nil {
			t.Fatalf("load %s: %v", id, err)
		}
		if m.SeasonNum != want {
			t.Fatalf("%s season = %d, want %d", id, m.SeasonNum, want)
		}
	}
	assertSeason("drifted", 1)
	assertSeason("same", 1)
	assertSeason("multi", 4)
	assertSeason("noseason", 2)

	// 幂等：再跑一次不应再有改动。
	if got := sc.reconcileEpisodeSeasons(t.Context(), &lib); got != 0 {
		t.Fatalf("second run changed = %d, want 0", got)
	}
}

// TestReconcileEpisodeSeasonsSkipsMovies 电影行（无集号）不参与季号回正。
func TestReconcileEpisodeSeasonsSkipsMovies(t *testing.T) {
	sc, repos := newScannerTestEnv(t)
	root := t.TempDir()
	lib := model.Library{Name: "电影", Path: root, Type: "movie", Enabled: true}
	if err := repos.Library.Create(t.Context(), &lib); err != nil {
		t.Fatal(err)
	}
	movie := model.Media{
		Base:      model.Base{ID: "movie"},
		LibraryID: lib.ID,
		Title:     "某电影",
		Path:      filepath.Join(root, "某电影 (2020)", "某电影 (2020).mkv"),
		SeasonNum: 1,
	}
	if err := repos.DB.Create(&movie).Error; err != nil {
		t.Fatalf("create media: %v", err)
	}
	if got := sc.reconcileEpisodeSeasons(t.Context(), &lib); got != 0 {
		t.Fatalf("changed = %d, want 0", got)
	}
}
