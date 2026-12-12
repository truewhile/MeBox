package service

import (
	"context"
	"path/filepath"
	"testing"

	"go.uber.org/zap"
	"go.uber.org/zap/zapcore"
	"go.uber.org/zap/zaptest/observer"

	"github.com/truewhile/MeBox/internal/config"
	"github.com/truewhile/MeBox/internal/model"
	"github.com/truewhile/MeBox/internal/repository"
)

// newTMDbWriteGuardFixture 起一套最小环境：内存库 + 只带 observation logger 的
// ScraperService（不挂任何 provider，避免守卫测试摸网络）+ 一个 movie 库。
func newTMDbWriteGuardFixture(t *testing.T) (*ScraperService, *repository.Container, *observer.ObservedLogs, *model.Library) {
	t.Helper()
	_, repos, closeServer := newTestScraper(t)
	t.Cleanup(closeServer)
	if err := repos.DB.AutoMigrate(&model.Setting{}); err != nil {
		t.Fatal(err)
	}
	// 内存库在进程内共享，别的用例可能留过这个 key：每个用例都从「无设置」开始。
	if err := repos.Setting.Delete(t.Context(), strictTMDbWriteSettingKey); err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = repos.Setting.Delete(context.Background(), strictTMDbWriteSettingKey) })

	core, logs := observer.New(zapcore.InfoLevel)
	logger := zap.New(core)
	scraper := NewScraperService(&config.Config{}, logger, repos, nil, nil, nil, nil, NewHub(logger))

	lib := model.Library{Name: "电影", Path: t.TempDir(), Type: "movie", Enabled: true}
	if err := repos.DB.Create(&lib).Error; err != nil {
		t.Fatal(err)
	}
	return scraper, repos, logs, &lib
}

func createTMDbWriteGuardMedia(t *testing.T, repos *repository.Container, lib *model.Library, title string, year, tmdbID int) *model.Media {
	t.Helper()
	media := model.Media{
		LibraryID:    lib.ID,
		Title:        title,
		Path:         filepath.Join(lib.Path, title+".mkv"),
		Year:         year,
		TMDbID:       tmdbID,
		Overview:     "old overview",
		PosterURL:    "https://example.com/old-poster.jpg",
		BackdropURL:  "https://example.com/old-backdrop.jpg",
		Rating:       1.5,
		ReleaseDate:  "2010-07-16",
		ScrapeStatus: "pending",
	}
	if err := repos.DB.Create(&media).Error; err != nil {
		t.Fatal(err)
	}
	return &media
}

func reloadTMDbWriteGuardMedia(t *testing.T, repos *repository.Container, mediaID string) model.Media {
	t.Helper()
	var stored model.Media
	if err := repos.DB.First(&stored, "id = ?", mediaID).Error; err != nil {
		t.Fatal(err)
	}
	return stored
}

func assertMediaUnchanged(t *testing.T, got, want model.Media) {
	t.Helper()
	if got.Title != want.Title || got.Overview != want.Overview || got.PosterURL != want.PosterURL ||
		got.BackdropURL != want.BackdropURL || got.Year != want.Year || got.Rating != want.Rating ||
		got.ReleaseDate != want.ReleaseDate || got.TMDbID != want.TMDbID || got.ScrapeStatus != want.ScrapeStatus {
		t.Fatalf("整块跳过失败，行被改了：\n got=%#v\nwant=%#v", got, want)
	}
}

// 场景 1：旧 id 为空 + 标题可信 —— 首次写入照常落库。
func TestTMDbIDWriteGuardAllowsFirstWrite(t *testing.T) {
	scraper, repos, _, lib := newTMDbWriteGuardFixture(t)
	media := createTMDbWriteGuardMedia(t, repos, lib, "Inception", 2010, 0)
	before := reloadTMDbWriteGuardMedia(t, repos, media.ID)
	match := &Match{
		Provider: "tmdb", TMDbID: 27205, Title: "Inception", Year: 2010,
		Overview: "new overview", PosterURL: "https://example.com/new-poster.jpg",
		BackdropURL: "https://example.com/new-backdrop.jpg", Rating: 8.4, ReleaseDate: "2010-07-15",
	}

	if err := scraper.applyProviderMatchWithOptions(t.Context(), media, lib, match, ScrapeOptions{MatchQuery: "Inception"}); err != nil {
		t.Fatal(err)
	}
	got := reloadTMDbWriteGuardMedia(t, repos, media.ID)
	if got.TMDbID != 27205 {
		t.Fatalf("tm_db_id = %d, want 27205 (首次写入必须放行)", got.TMDbID)
	}
	if got.Title != match.Title || got.Overview != match.Overview || got.PosterURL != match.PosterURL ||
		got.Year != match.Year || got.ScrapeStatus != "matched" {
		t.Fatalf("通过守卫后字段没整块更新：%#v (before %#v)", got, before)
	}
}

// 场景 2：旧 id 存在 + 新匹配标题不可信 —— 整块跳过，旧 id 与旧元数据都保留。
func TestTMDbIDWriteGuardRejectsUntrustedTitle(t *testing.T) {
	scraper, repos, logs, lib := newTMDbWriteGuardFixture(t)
	media := createTMDbWriteGuardMedia(t, repos, lib, "0.strm", 2010, 999)
	before := reloadTMDbWriteGuardMedia(t, repos, media.ID)
	match := &Match{
		Provider: "tmdb", TMDbID: 27205, Title: "Inception", Year: 2010,
		Overview: "new overview", PosterURL: "https://example.com/new-poster.jpg",
	}

	if err := scraper.applyProviderMatchWithOptions(t.Context(), media, lib, match, ScrapeOptions{MatchQuery: "A"}); err != nil {
		t.Fatal(err)
	}
	assertMediaUnchanged(t, reloadTMDbWriteGuardMedia(t, repos, media.ID), before)

	entries := logs.FilterMessage("tmdb match rejected").All()
	if len(entries) != 1 {
		t.Fatalf("rejected log entries = %d, want 1", len(entries))
	}
	fields := entries[0].ContextMap()
	if fields["media_id"] != media.ID {
		t.Fatalf("log media_id = %v, want %s", fields["media_id"], media.ID)
	}
	if fields["old_tmdb_id"] != int64(999) || fields["new_tmdb_id"] != int64(27205) {
		t.Fatalf("log ids = %v/%v, want 999/27205", fields["old_tmdb_id"], fields["new_tmdb_id"])
	}
	if fields["reason"] != "title_untrusted" {
		t.Fatalf("log reason = %v, want title_untrusted", fields["reason"])
	}
	if fields["scope"] != "existing_id_protected" {
		t.Fatalf("log scope = %v, want existing_id_protected", fields["scope"])
	}
}

// 场景 3：旧 id 存在 + 标题可信但年份差 2 —— 整块跳过。
func TestTMDbIDWriteGuardRejectsYearMismatch(t *testing.T) {
	scraper, repos, logs, lib := newTMDbWriteGuardFixture(t)
	media := createTMDbWriteGuardMedia(t, repos, lib, "Inception", 2010, 999)
	before := reloadTMDbWriteGuardMedia(t, repos, media.ID)
	match := &Match{Provider: "tmdb", TMDbID: 27205, Title: "Inception", Year: 2012, Overview: "new overview"}

	if err := scraper.applyProviderMatchWithOptions(t.Context(), media, lib, match, ScrapeOptions{MatchQuery: "Inception"}); err != nil {
		t.Fatal(err)
	}
	assertMediaUnchanged(t, reloadTMDbWriteGuardMedia(t, repos, media.ID), before)
	entries := logs.FilterMessage("tmdb match rejected").All()
	if len(entries) != 1 {
		t.Fatalf("rejected log entries = %d, want 1", len(entries))
	}
	fields := entries[0].ContextMap()
	if fields["reason"] != "year_mismatch" || fields["scope"] != "existing_id_protected" {
		t.Fatalf("log reason/scope = %v/%v, want year_mismatch/existing_id_protected", fields["reason"], fields["scope"])
	}
}

// 场景 4：旧 id 存在 + 标题可信 + 年份差 1 或一方缺年份 —— 整块放行。
func TestTMDbIDWriteGuardAllowsCloseOrMissingYear(t *testing.T) {
	cases := []struct {
		name      string
		matchYear int
	}{
		{name: "年份差 1", matchYear: 2011},
		{name: "匹配方缺年份", matchYear: 0},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			scraper, repos, logs, lib := newTMDbWriteGuardFixture(t)
			media := createTMDbWriteGuardMedia(t, repos, lib, "Inception", 2010, 999)
			match := &Match{Provider: "tmdb", TMDbID: 27205, Title: "Inception", Year: tc.matchYear, Overview: "new overview"}

			if err := scraper.applyProviderMatchWithOptions(t.Context(), media, lib, match, ScrapeOptions{MatchQuery: "Inception"}); err != nil {
				t.Fatal(err)
			}
			got := reloadTMDbWriteGuardMedia(t, repos, media.ID)
			if got.TMDbID != 27205 {
				t.Fatalf("tm_db_id = %d, want 27205 (标题可信 + 年份差 ≤1 或缺年份必须放行)", got.TMDbID)
			}
			if got.Overview != match.Overview {
				t.Fatalf("overview = %q, want %q (通过守卫后必须整块更新)", got.Overview, match.Overview)
			}
			if len(logs.FilterMessage("tmdb match rejected").All()) != 0 {
				t.Fatal("不该打 rejected 日志")
			}
		})
	}
}

// 场景 5：首次匹配不可信 —— 一行都不写，状态不动，reason=first_match_untrusted。
func TestTMDbIDWriteGuardRejectsUntrustedFirstMatch(t *testing.T) {
	scraper, repos, logs, lib := newTMDbWriteGuardFixture(t)
	media := createTMDbWriteGuardMedia(t, repos, lib, "0.strm", 2010, 0)
	before := reloadTMDbWriteGuardMedia(t, repos, media.ID)
	match := &Match{
		Provider: "tmdb", TMDbID: 27205, Title: "Inception", Year: 2010,
		Overview: "new overview", PosterURL: "https://example.com/new-poster.jpg",
	}

	if err := scraper.applyProviderMatchWithOptions(t.Context(), media, lib, match, ScrapeOptions{MatchQuery: "A"}); err != nil {
		t.Fatal(err)
	}
	assertMediaUnchanged(t, reloadTMDbWriteGuardMedia(t, repos, media.ID), before)

	entries := logs.FilterMessage("tmdb match rejected").All()
	if len(entries) != 1 {
		t.Fatalf("rejected log entries = %d, want 1", len(entries))
	}
	fields := entries[0].ContextMap()
	if fields["reason"] != "first_match_untrusted" || fields["scope"] != "first_match_untrusted" {
		t.Fatalf("log reason/scope = %v/%v, want first_match_untrusted", fields["reason"], fields["scope"])
	}
}

// 场景 6：scraper.strict_tmdb_write=false —— 回到无条件整块写入。
func TestTMDbIDWriteGuardDisabledKeepsLegacyBehavior(t *testing.T) {
	scraper, repos, logs, lib := newTMDbWriteGuardFixture(t)
	if err := repos.Setting.Set(t.Context(), strictTMDbWriteSettingKey, "false"); err != nil {
		t.Fatal(err)
	}
	media := createTMDbWriteGuardMedia(t, repos, lib, "0.strm", 2010, 999)
	match := &Match{
		Provider: "tmdb", TMDbID: 27205, Title: "Inception", Year: 2010,
		Overview: "new overview", PosterURL: "https://example.com/new-poster.jpg",
	}

	if err := scraper.applyProviderMatchWithOptions(t.Context(), media, lib, match, ScrapeOptions{MatchQuery: "A"}); err != nil {
		t.Fatal(err)
	}
	got := reloadTMDbWriteGuardMedia(t, repos, media.ID)
	if got.TMDbID != 27205 || got.Title != match.Title || got.Overview != match.Overview ||
		got.PosterURL != match.PosterURL || got.ScrapeStatus != "matched" {
		t.Fatalf("开关关闭时必须恢复旧行为，got=%#v", got)
	}
	if len(logs.FilterMessage("tmdb match rejected").All()) != 0 {
		t.Fatal("开关关闭时不该打 rejected 日志")
	}
}
