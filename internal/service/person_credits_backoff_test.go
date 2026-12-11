package service

import (
	"fmt"
	"net/http"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"gorm.io/gorm"

	"github.com/truewhile/MeBox/internal/model"
)

// fakeCreditsClock 是退避表的可控时钟：批内 worker 与测试主线程同时读，必须加锁。
type fakeCreditsClock struct {
	mu sync.Mutex
	at time.Time
}

func newFakeCreditsClock() *fakeCreditsClock {
	return &fakeCreditsClock{at: time.Date(2026, 1, 1, 0, 0, 0, 0, time.UTC)}
}

func (c *fakeCreditsClock) now() time.Time {
	c.mu.Lock()
	defer c.mu.Unlock()
	return c.at
}

func (c *fakeCreditsClock) advance(d time.Duration) {
	c.mu.Lock()
	defer c.mu.Unlock()
	c.at = c.at.Add(d)
}

// seedCreditsBackfillEpisodes 造 n 条「已匹配、没有演职员」的剧集行，共用同一个 TMDb 条目。
func seedCreditsBackfillEpisodes(t *testing.T, db *gorm.DB, n, tmdbID int) []model.Media {
	t.Helper()
	lib := model.Library{Name: "剧集", Path: "/media/library/show", Type: "tv", Enabled: true}
	if err := db.Create(&lib).Error; err != nil {
		t.Fatalf("create library: %v", err)
	}
	out := make([]model.Media, 0, n)
	for i := 0; i < n; i++ {
		media := model.Media{
			LibraryID:    lib.ID,
			Title:        "示例番剧",
			Path:         fmt.Sprintf("/media/library/show/S01E%02d.mkv", i+1),
			SeasonNum:    1,
			EpisodeNum:   i + 1,
			TMDbID:       tmdbID,
			ScrapeStatus: "matched",
			Year:         2024,
		}
		if err := db.Create(&media).Error; err != nil {
			t.Fatalf("create episode #%d: %v", i+1, err)
		}
		out = append(out, media)
	}
	return out
}

// seedCreditsBackfillMovie 造一条「已匹配、没有演职员」的电影行。
func seedCreditsBackfillMovie(t *testing.T, db *gorm.DB, tmdbID int) model.Media {
	t.Helper()
	lib := model.Library{Name: "电影库", Path: "/media/library/movies", Type: "movie", Enabled: true}
	if err := db.Create(&lib).Error; err != nil {
		t.Fatalf("create library: %v", err)
	}
	media := model.Media{
		LibraryID:    lib.ID,
		Title:        "示例电影",
		Path:         "/media/library/movies/SHOW-1001.mkv",
		TMDbID:       tmdbID,
		ScrapeStatus: "matched",
		Year:         2024,
	}
	if err := db.Create(&media).Error; err != nil {
		t.Fatalf("create movie: %v", err)
	}
	return media
}

// TestBackfillCreditsFailureEntersBackoff 覆盖「拉 credits 失败 → 按 TMDb 条目退避」：
// 同一部剧的多集只发一次请求，退避期内不再重打，到期后重新落进候选。
func TestBackfillCreditsFailureEntersBackoff(t *testing.T) {
	var calls atomic.Int32
	mux := http.NewServeMux()
	mux.HandleFunc("/", func(w http.ResponseWriter, r *http.Request) {
		calls.Add(1)
		w.WriteHeader(http.StatusInternalServerError)
	})
	scraper, persons, db := newPersonTriggerFixture(t, mux)
	clock := newFakeCreditsClock()
	scraper.credits.now = clock.now

	episodes := seedCreditsBackfillEpisodes(t, db, 3, 11)
	key := personCreditsKey{tmdbID: 11, mediaType: "tv"}

	if synced, err := scraper.BackfillMediaPeople(t.Context(), 10, 2); err != nil || synced != 0 {
		t.Fatalf("backfill = (%d, %v), want (0, nil)", synced, err)
	}
	if got := calls.Load(); got != 1 {
		t.Fatalf("tmdb 请求数 = %d, want 1（同一部剧的多集只该打一次）", got)
	}
	if scraper.credits.ready(key) {
		t.Fatal("请求失败后该 TMDb 条目必须进入退避")
	}
	for _, episode := range episodes {
		if n, err := persons.CountMediaPeople(t.Context(), episode.ID); err != nil || n != 0 {
			t.Fatalf("失败后不应有关系行: media=%s n=%d err=%v", episode.ID, n, err)
		}
	}

	// 退避期内再跑一轮：候选被跳过，不再打 TMDb。
	if synced, err := scraper.BackfillMediaPeople(t.Context(), 10, 2); err != nil || synced != 0 {
		t.Fatalf("退避期内 backfill = (%d, %v), want (0, nil)", synced, err)
	}
	if got := calls.Load(); got != 1 {
		t.Fatalf("退避期内又打了 TMDb: calls = %d, want 1", got)
	}

	// 退避到期：条目重新可用，重新尝试（假 TMDb 仍是 500，所以还是 0 条）。
	clock.advance(personCreditsFailureBase)
	if !scraper.credits.ready(key) {
		t.Fatal("退避到期后必须允许重试")
	}
	if _, err := scraper.BackfillMediaPeople(t.Context(), 10, 2); err != nil {
		t.Fatalf("到期后 backfill: %v", err)
	}
	if got := calls.Load(); got != 2 {
		t.Fatalf("到期后 tmdb 请求数 = %d, want 2（必须重新被选中）", got)
	}
}

// TestBackfillCreditsEmptyResultEntersCooldown 覆盖「TMDb 条目本身 0 演职员 → 冷却」：
// 空结果不算失败、也不写关系行，但必须留标记，否则每轮扫描都白占配额。
func TestBackfillCreditsEmptyResultEntersCooldown(t *testing.T) {
	var calls atomic.Int32
	mux := http.NewServeMux()
	mux.HandleFunc("/", func(w http.ResponseWriter, r *http.Request) {
		calls.Add(1)
		writeJSON(w, map[string]any{
			"credits":           map[string]any{"cast": []map[string]any{}, "crew": []map[string]any{}},
			"aggregate_credits": map[string]any{"cast": []map[string]any{}, "crew": []map[string]any{}},
		})
	})
	scraper, persons, db := newPersonTriggerFixture(t, mux)
	clock := newFakeCreditsClock()
	scraper.credits.now = clock.now

	episodes := seedCreditsBackfillEpisodes(t, db, 2, 22)
	key := personCreditsKey{tmdbID: 22, mediaType: "tv"}

	if synced, err := scraper.BackfillMediaPeople(t.Context(), 10, 2); err != nil || synced != 0 {
		t.Fatalf("backfill = (%d, %v), want (0, nil)", synced, err)
	}
	if got := calls.Load(); got != 1 {
		t.Fatalf("tmdb 请求数 = %d, want 1", got)
	}
	if scraper.credits.ready(key) {
		t.Fatal("空结果必须进入冷却")
	}
	for _, episode := range episodes {
		if n, err := persons.CountMediaPeople(t.Context(), episode.ID); err != nil || n != 0 {
			t.Fatalf("空结果不应写关系行: media=%s n=%d err=%v", episode.ID, n, err)
		}
	}

	// 冷却期内再跑一轮：不再打 TMDb。
	if _, err := scraper.BackfillMediaPeople(t.Context(), 10, 2); err != nil {
		t.Fatalf("冷却期内 backfill: %v", err)
	}
	if got := calls.Load(); got != 1 {
		t.Fatalf("冷却期内又打了 TMDb: calls = %d, want 1", got)
	}

	// 冷却到期：重新被选中（仍然空，所以只再打一次）。
	clock.advance(personCreditsEmptyCooldown)
	if !scraper.credits.ready(key) {
		t.Fatal("冷却到期后必须允许重试")
	}
	if _, err := scraper.BackfillMediaPeople(t.Context(), 10, 2); err != nil {
		t.Fatalf("到期后 backfill: %v", err)
	}
	if got := calls.Load(); got != 2 {
		t.Fatalf("到期后 tmdb 请求数 = %d, want 2", got)
	}
}

// TestBackfillCreditsSuccessWritesRelations 覆盖正常分支：写入 media_people，
// 清掉退避记录，补过的行不会再被挑中。
func TestBackfillCreditsSuccessWritesRelations(t *testing.T) {
	var calls atomic.Int32
	mux := http.NewServeMux()
	mux.HandleFunc("/", func(w http.ResponseWriter, r *http.Request) {
		calls.Add(1)
		writeJSON(w, map[string]any{
			"credits": map[string]any{
				"cast": []map[string]any{{"id": 101, "name": "演员甲", "character": "主角", "order": 0}},
				"crew": []map[string]any{{"id": 201, "name": "导演甲", "job": "Director", "department": "Directing"}},
			},
		})
	})
	scraper, persons, db := newPersonTriggerFixture(t, mux)
	clock := newFakeCreditsClock()
	scraper.credits.now = clock.now

	media := seedCreditsBackfillMovie(t, db, 11)
	key := personCreditsKey{tmdbID: 11, mediaType: "movie"}

	synced, err := scraper.BackfillMediaPeople(t.Context(), 10, 2)
	if err != nil || synced != 1 {
		t.Fatalf("backfill = (%d, %v), want (1, nil)", synced, err)
	}
	if n, err := persons.CountMediaPeople(t.Context(), media.ID); err != nil || n != 2 {
		t.Fatalf("media_people = %d err=%v, want 2", n, err)
	}
	if got := calls.Load(); got != 1 {
		t.Fatalf("tmdb 请求数 = %d, want 1", got)
	}
	if !scraper.credits.ready(key) {
		t.Fatal("采到人之后不应留下退避记录")
	}

	// 已经有关系行：NOT EXISTS 让这一行落选，不会再发请求。
	if synced, err := scraper.BackfillMediaPeople(t.Context(), 10, 2); err != nil || synced != 0 {
		t.Fatalf("补过之后再 backfill = (%d, %v), want (0, nil)", synced, err)
	}
	if got := calls.Load(); got != 1 {
		t.Fatalf("补过的媒体被重复采集: calls = %d, want 1", got)
	}
}

// TestPersonCreditsBackoffEscalatesAndCaps 覆盖退避时长：连续失败翻倍、封顶。
func TestPersonCreditsBackoffEscalatesAndCaps(t *testing.T) {
	backoff := newPersonCreditsBackoff()
	clock := newFakeCreditsClock()
	backoff.now = clock.now
	key := personCreditsKey{tmdbID: 11, mediaType: "movie"}

	want := []time.Duration{
		10 * time.Minute,
		20 * time.Minute,
		40 * time.Minute,
		80 * time.Minute,
		160 * time.Minute,
		320 * time.Minute,
		personCreditsFailureMax,
	}
	for i, expect := range want {
		if got := backoff.recordFailure(key); got != expect {
			t.Fatalf("第 %d 次失败的退避 = %s, want %s", i+1, got, expect)
		}
		if backoff.ready(key) {
			t.Fatalf("第 %d 次失败后仍在冷却，ready 应为 false", i+1)
		}
		clock.advance(expect)
		if !backoff.ready(key) {
			t.Fatalf("第 %d 次失败退避到期后 ready 应为 true", i+1)
		}
	}

	// 采到人清空记录，下一次失败从 10 分钟重新开始。
	backoff.recordSuccess(key)
	if !backoff.ready(key) {
		t.Fatal("成功之后必须清空退避记录")
	}
	if got := backoff.recordFailure(key); got != personCreditsFailureBase {
		t.Fatalf("成功后的首次失败退避 = %s, want %s", got, personCreditsFailureBase)
	}
}
