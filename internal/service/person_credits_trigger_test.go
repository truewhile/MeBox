package service

import (
	"context"
	"net/http"
	"net/http/httptest"
	"strings"
	"sync/atomic"
	"testing"
	"time"

	"github.com/glebarez/sqlite"
	"go.uber.org/zap"
	"gorm.io/gorm"
	"gorm.io/gorm/logger"

	"github.com/truewhile/MeBox/internal/config"
	"github.com/truewhile/MeBox/internal/model"
	"github.com/truewhile/MeBox/internal/repository"
)

// newPersonTriggerFixture 起一套「刮削 + 人员采集」共用的假 TMDb 与内存库。
//
// 用 shared cache 的具名内存库并限成单连接：后台 goroutine 与测试主线程会同时
// 访问 sqlite，默认的 :memory: 每个连接一份库，异步任务会看到空表。
func newPersonTriggerFixture(t *testing.T, handler http.Handler) (*ScraperService, *PersonSyncService, *gorm.DB) {
	t.Helper()
	server := httptest.NewServer(handler)
	t.Cleanup(server.Close)

	cfg := &config.Config{Secrets: config.SecretsConfig{
		TMDbAPIKey:     "test-key",
		TMDbAPIProxy:   server.URL,
		TMDbImageProxy: "https://image.example/t/p",
	}}
	name := strings.NewReplacer("/", "_", " ", "_").Replace(t.Name())
	db, err := gorm.Open(sqlite.Open("file:"+name+"?mode=memory&cache=shared"), &gorm.Config{
		Logger: logger.Default.LogMode(logger.Silent),
	})
	if err != nil {
		t.Fatalf("open sqlite: %v", err)
	}
	sqlDB, err := db.DB()
	if err != nil {
		t.Fatalf("sql db: %v", err)
	}
	sqlDB.SetMaxOpenConns(1)
	t.Cleanup(func() { _ = sqlDB.Close() })
	if err := db.AutoMigrate(&model.Library{}, &model.Media{}, &model.Person{}, &model.MediaPerson{}); err != nil {
		t.Fatalf("migrate: %v", err)
	}

	repos := repository.New(db)
	log := zap.NewNop()
	tmdb := NewTMDbProvider(cfg, log, nil)
	persons := NewPersonSyncService(cfg, log, repos).SetTMDbProvider(tmdb)
	// 单测不该为限流等 250ms × N。
	persons.limiter = newTMDbRateLimiter(0)
	scraper := NewScraperService(cfg, log, repos, tmdb, nil, nil, nil, NewHub(log)).SetPersonSync(persons)
	return scraper, persons, db
}

// personCreditsFixture 是假 TMDb 的演职员响应：1 个演员 + 1 个导演。
const personCreditsFixture = `{
	"id": 11,
	"title": "落库电影",
	"genres": [{"name": "剧情"}],
	"credits": {
		"cast": [{"id": 101, "name": "演员甲", "character": "主角", "order": 0, "popularity": 5.5, "gender": 2}],
		"crew": [{"id": 201, "name": "导演甲", "job": "Director", "department": "Directing"}]
	}
}`

func newScrapeFixtureMedia(t *testing.T, db *gorm.DB) model.Media {
	t.Helper()
	lib := model.Library{Name: "电影", Path: "/media/movies", Type: "movie", Enabled: true}
	if err := db.Create(&lib).Error; err != nil {
		t.Fatalf("create library: %v", err)
	}
	media := model.Media{
		LibraryID:    lib.ID,
		Title:        "落库电影",
		Path:         "/media/movies/落库电影.2024.mkv",
		ScrapeStatus: "pending",
	}
	if err := db.Create(&media).Error; err != nil {
		t.Fatalf("create media: %v", err)
	}
	return media
}

// waitForMediaPeople 轮询等待异步采集落库：后台任务与测试主线程并发，只能短轮询。
func waitForMediaPeople(t *testing.T, persons *PersonSyncService, mediaID string, want int) {
	t.Helper()
	deadline := time.Now().Add(3 * time.Second)
	var got int64
	for {
		n, err := persons.CountMediaPeople(t.Context(), mediaID)
		if err != nil {
			t.Fatalf("count media people: %v", err)
		}
		got = n
		if n >= int64(want) {
			return
		}
		if time.Now().After(deadline) {
			t.Fatalf("media_people = %d, want >= %d（异步采集超时）", got, want)
		}
		time.Sleep(10 * time.Millisecond)
	}
}

// TestScrapeMatchTriggersPersonSyncAsync 覆盖「刮削写库成功后异步采演职员 + 补简介」。
func TestScrapeMatchTriggersPersonSyncAsync(t *testing.T) {
	mux := http.NewServeMux()
	mux.HandleFunc("/movie/11", func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Content-Type", "application/json")
		_, _ = w.Write([]byte(personCreditsFixture))
	})
	mux.HandleFunc("/person/101", func(w http.ResponseWriter, r *http.Request) {
		writeJSON(w, map[string]any{
			"id": 101, "name": "演员甲",
			"biography": "简介甲", "birthday": "1970-01-01", "place_of_birth": "北京",
		})
	})
	scraper, persons, db := newPersonTriggerFixture(t, mux)
	media := newScrapeFixtureMedia(t, db)

	if _, err := scraper.ApplyManualMatch(t.Context(), media.ID, ManualScrapeRequest{
		Source: "manual", MediaType: "movie", Title: "落库电影", TMDbID: 11, Year: 2024,
	}); err != nil {
		t.Fatalf("apply manual match: %v", err)
	}

	waitForMediaPeople(t, persons, media.ID, 2)

	// 补简介同样在后台：继续轮询到演员甲拿到简介为止。
	deadline := time.Now().Add(3 * time.Second)
	for {
		var actor model.Person
		if err := db.Where("tmdb_person_id = ?", 101).First(&actor).Error; err != nil {
			t.Fatalf("load person 101: %v", err)
		}
		if strings.TrimSpace(actor.Overview) == "简介甲" {
			break
		}
		if time.Now().After(deadline) {
			t.Fatalf("人员简介未补全: %#v（异步补全超时）", actor)
		}
		time.Sleep(10 * time.Millisecond)
	}

	var rels int64
	if err := db.Model(&model.MediaPerson{}).Where("media_id = ?", media.ID).Count(&rels).Error; err != nil {
		t.Fatalf("count relations: %v", err)
	}
	if rels != 2 {
		t.Fatalf("media_people = %d, want 2", rels)
	}
}

// TestScrapeMatchSurvivesPersonSyncFailure 覆盖「人员采集失败不影响刮削结果」。
//
// 假 TMDb 对所有详情请求返回 500：刮削（手动匹配）必须照常写库返回成功，
// 后台采集只记 warn，persons / media_people 保持为空。
func TestScrapeMatchSurvivesPersonSyncFailure(t *testing.T) {
	var calls atomic.Int32
	mux := http.NewServeMux()
	mux.HandleFunc("/", func(w http.ResponseWriter, r *http.Request) {
		calls.Add(1)
		w.WriteHeader(http.StatusInternalServerError)
	})
	scraper, persons, db := newPersonTriggerFixture(t, mux)
	media := newScrapeFixtureMedia(t, db)

	got, err := scraper.ApplyManualMatch(t.Context(), media.ID, ManualScrapeRequest{
		Source: "manual", MediaType: "movie", Title: "落库电影", TMDbID: 11, Year: 2024,
	})
	if err != nil {
		t.Fatalf("人员采集失败必须不影响刮削: %v", err)
	}
	if got == nil || got.TMDbID != 11 || got.ScrapeStatus != "matched" {
		t.Fatalf("刮削结果未落库: %#v", got)
	}

	// 后台任务确实跑过（打过 TMDb）但写入被 500 挡住。
	deadline := time.Now().Add(2 * time.Second)
	for calls.Load() == 0 && time.Now().Before(deadline) {
		time.Sleep(10 * time.Millisecond)
	}
	if calls.Load() == 0 {
		t.Fatal("后台人员采集没有发出请求")
	}
	time.Sleep(100 * time.Millisecond)
	if n, err := persons.CountMediaPeople(t.Context(), media.ID); err != nil || n != 0 {
		t.Fatalf("采集失败后不应有关系行: n=%d err=%v", n, err)
	}
}

// TestBackfillMediaPeopleFillsOnlyMissingRows 覆盖扫描后补采：只挑没有关系行的媒体。
func TestBackfillMediaPeopleFillsOnlyMissingRows(t *testing.T) {
	mux := http.NewServeMux()
	mux.HandleFunc("/movie/11", func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Content-Type", "application/json")
		_, _ = w.Write([]byte(personCreditsFixture))
	})
	scraper, persons, db := newPersonTriggerFixture(t, mux)

	missing := newScrapeFixtureMedia(t, db)
	// 已经采过人的行不能被重复采集：预置一条人员和一条关系。
	filled := model.Media{
		LibraryID:    missing.LibraryID,
		Title:        "已有人员",
		Path:         "/media/movies/已有人.mkv",
		TMDbID:       11,
		ScrapeStatus: "matched",
	}
	if err := db.Create(&filled).Error; err != nil {
		t.Fatalf("create filled media: %v", err)
	}
	stored, err := persons.repo.UpsertPerson(t.Context(), &model.Person{Name: "既有演员", TMDBPersonID: 999})
	if err != nil {
		t.Fatalf("upsert person: %v", err)
	}
	if err := persons.repo.UpsertMediaPerson(t.Context(), &model.MediaPerson{
		MediaID: filled.ID, PersonID: stored.ID, Kind: model.MediaPersonKindCast, TMDBPersonID: 999,
	}); err != nil {
		t.Fatalf("upsert relation: %v", err)
	}
	// 未匹配的行没有可采集的来源，同样必须被跳过。
	if err := db.Model(&model.Media{}).Where("id = ?", missing.ID).
		Updates(map[string]any{"tm_db_id": 11, "scrape_status": "matched"}).Error; err != nil {
		t.Fatalf("mark matched: %v", err)
	}

	synced, err := scraper.BackfillMediaPeople(t.Context(), 10, 2)
	if err != nil {
		t.Fatalf("backfill: %v", err)
	}
	if synced != 1 {
		t.Fatalf("synced = %d, want 1（只补缺人的那一条）", synced)
	}
	waitForMediaPeople(t, persons, missing.ID, 2)

	var filledRels int64
	if err := db.Model(&model.MediaPerson{}).Where("media_id = ?", filled.ID).Count(&filledRels).Error; err != nil {
		t.Fatalf("count filled relations: %v", err)
	}
	if filledRels != 1 {
		t.Fatalf("已有人员的媒体被重复采集: media_people = %d, want 1", filledRels)
	}
}

// TestPersonCreditsMediaType 覆盖端点选择：有季集按 tv，否则回落到调用方类型。
func TestPersonCreditsMediaType(t *testing.T) {
	cases := []struct {
		season, episode int
		fallback        string
		want            string
	}{
		{0, 0, "movie", "movie"},
		{1, 0, "movie", "tv"},
		{0, 3, "", "tv"},
		{0, 0, "tv", "tv"},
		{0, 0, "TV", "tv"},
	}
	for _, tc := range cases {
		if got := personCreditsMediaType(tc.season, tc.episode, tc.fallback); got != tc.want {
			t.Fatalf("personCreditsMediaType(%d,%d,%q) = %q, want %q",
				tc.season, tc.episode, tc.fallback, got, tc.want)
		}
	}
}

// TestRefreshMediaPeopleReturnsStats 覆盖手动刷新入口的同步统计与错误分支。
func TestRefreshMediaPeopleReturnsStats(t *testing.T) {
	mux := http.NewServeMux()
	mux.HandleFunc("/movie/11", func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Content-Type", "application/json")
		_, _ = w.Write([]byte(personCreditsFixture))
	})
	mux.HandleFunc("/person/", func(w http.ResponseWriter, r *http.Request) {
		writeJSON(w, map[string]any{
			"id": 101, "name": "演员甲", "biography": "简介甲", "birthday": "1970-01-01",
		})
	})
	scraper, _, db := newPersonTriggerFixture(t, mux)
	media := newScrapeFixtureMedia(t, db)
	if err := db.Model(&model.Media{}).Where("id = ?", media.ID).
		Updates(map[string]any{"tm_db_id": 11, "scrape_status": "matched"}).Error; err != nil {
		t.Fatalf("seed media ids: %v", err)
	}

	res, err := scraper.RefreshMediaPeople(t.Context(), media.ID)
	if err != nil {
		t.Fatalf("refresh: %v", err)
	}
	if res.Synced != 2 || res.Relations != 2 || res.Enriched != 2 {
		t.Fatalf("refresh result = %#v, want synced=2 relations=2 enriched=2", res)
	}

	if _, err := scraper.RefreshMediaPeople(t.Context(), "media-missing"); err != ErrMediaNotFound {
		t.Fatalf("未知 id 应返回 ErrMediaNotFound, got %v", err)
	}

	noTmdb := model.Media{LibraryID: media.LibraryID, Title: "没有 id", Path: "/media/movies/b.mkv"}
	if err := db.Create(&noTmdb).Error; err != nil {
		t.Fatalf("create no-tmdb media: %v", err)
	}
	if _, err := scraper.RefreshMediaPeople(context.Background(), noTmdb.ID); err != ErrMediaWithoutTMDbID {
		t.Fatalf("无 tm_db_id 应返回 ErrMediaWithoutTMDbID, got %v", err)
	}
}
