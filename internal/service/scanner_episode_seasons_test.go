package service

import (
	"path/filepath"
	"testing"

	"github.com/truewhile/MeBox/internal/model"
)

func TestExplicitSeasonFromPathUsesNearestParent(t *testing.T) {
	cases := []struct {
		path string
		want int
	}{
		{filepath.FromSlash("/media/Season 1/Show/Season 2/Show.S02E01.mkv"), 2},
		{filepath.FromSlash("/media/Season 1/Show/Show.S01E01.mkv"), 1},
		{filepath.FromSlash("/media/Show/Show.S03E05.1080p.mkv"), 3},
		{filepath.FromSlash("/media/Show/第 5 集.mkv"), 0},
	}
	for _, c := range cases {
		got, ok := explicitSeasonFromPath(c.path)
		if c.want == 0 {
			if ok {
				t.Fatalf("%q -> %d, want no explicit season", c.path, got)
			}
			continue
		}
		if !ok || got != c.want {
			t.Fatalf("%q -> (%d,%v), want %d", c.path, got, ok, c.want)
		}
	}
}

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

// TestReconcileEpisodeSeasonsZeroesImplausibleSeason 守住「路径没有季标记、
// 库里 season_num 明显不可能」的脏数据（实测 73 / 99）：解析不出季号时无法
// 回正，但 > maxPlausibleSeason 的值必是脏的，归零表示「未识别」；
// ≤ 50 的行保持原值（保守，不猜）。显式季号回正的原有行为不受影响。
func TestReconcileEpisodeSeasonsZeroesImplausibleSeason(t *testing.T) {
	sc, repos := newScannerTestEnv(t)
	root := t.TempDir()
	lib := model.Library{Name: "剧集", Path: root, Type: "anime", Enabled: true}
	if err := repos.Library.Create(t.Context(), &lib); err != nil {
		t.Fatal(err)
	}

	rows := []model.Media{
		// 无季标记 + 季号 73 → 归零。
		{Base: model.Base{ID: "dirty73"}, LibraryID: lib.ID, Title: "某剧",
			Path: filepath.Join(root, "某剧", "第 9 集.strm"), SeasonNum: 73, EpisodeNum: 9},
		// 无季标记 + 季号 99 → 归零。
		{Base: model.Base{ID: "dirty99"}, LibraryID: lib.ID, Title: "另一剧",
			Path: filepath.Join(root, "另一剧", "第 12 集.strm"), SeasonNum: 99, EpisodeNum: 12},
		// 显式季号优先：原有回正行为不变（3 → 1）。
		{Base: model.Base{ID: "drifted"}, LibraryID: lib.ID, Title: "示例番剧",
			Path:      filepath.Join(root, "示例番剧 (2023)", "Season 1", "示例番剧 - S01E01 - 第 1 集.strm"),
			SeasonNum: 3, EpisodeNum: 1},
		// 无季标记但 49 ≤ 50：不动（保守）。
		{Base: model.Base{ID: "highbutok"}, LibraryID: lib.ID, Title: "长寿剧",
			Path: filepath.Join(root, "长寿剧", "第 3 集.strm"), SeasonNum: 49, EpisodeNum: 3},
		// 电影行（episode_num = 0）：即使季号离谱也不参与。
		{Base: model.Base{ID: "movie"}, LibraryID: lib.ID, Title: "某电影",
			Path: filepath.Join(root, "某电影 (2020)", "某电影 (2020).mkv"), SeasonNum: 73},
	}
	for i := range rows {
		if err := repos.DB.Create(&rows[i]).Error; err != nil {
			t.Fatalf("create media: %v", err)
		}
	}

	// 记下改前的 updated_at，用来验证归零走 UpdateColumn（不刷时间戳）。
	var before model.Media
	if err := repos.DB.First(&before, "id = ?", "dirty73").Error; err != nil {
		t.Fatalf("load dirty73: %v", err)
	}

	// 2 行归零 + 1 行显式回正。
	if got := sc.reconcileEpisodeSeasons(t.Context(), &lib); got != 3 {
		t.Fatalf("changed = %d, want 3", got)
	}

	cases := []struct {
		name string
		id   string
		want int
	}{
		{"season73_no_marker_zeroed", "dirty73", 0},
		{"season99_no_marker_zeroed", "dirty99", 0},
		{"explicit_season_still_normalized", "drifted", 1},
		{"season49_no_marker_kept", "highbutok", 49},
		{"movie_row_untouched", "movie", 73},
	}
	for _, c := range cases {
		t.Run(c.name, func(t *testing.T) {
			var m model.Media
			if err := repos.DB.First(&m, "id = ?", c.id).Error; err != nil {
				t.Fatalf("load %s: %v", c.id, err)
			}
			if m.SeasonNum != c.want {
				t.Fatalf("%s season = %d, want %d", c.id, m.SeasonNum, c.want)
			}
			t.Logf("%s season_num = %d（want %d）", c.id, m.SeasonNum, c.want)
		})
	}

	t.Run("updated_at_not_touched", func(t *testing.T) {
		var after model.Media
		if err := repos.DB.First(&after, "id = ?", "dirty73").Error; err != nil {
			t.Fatalf("reload dirty73: %v", err)
		}
		if !after.UpdatedAt.Equal(before.UpdatedAt) {
			t.Fatalf("dirty73 updated_at changed: %v → %v（应走 UpdateColumn）", before.UpdatedAt, after.UpdatedAt)
		}
		t.Logf("dirty73 updated_at 未变：%v", after.UpdatedAt)
	})

	// 幂等：再跑一次不应再有改动。
	t.Run("second_run_idempotent", func(t *testing.T) {
		if got := sc.reconcileEpisodeSeasons(t.Context(), &lib); got != 0 {
			t.Fatalf("second run changed = %d, want 0", got)
		}
		t.Logf("second run changed = 0")
	})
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
