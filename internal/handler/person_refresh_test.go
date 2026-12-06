package handler

import (
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"testing"

	"github.com/gin-gonic/gin"
	"github.com/glebarez/sqlite"
	"go.uber.org/zap"
	"gorm.io/gorm"

	"github.com/truewhile/MeBox/internal/config"
	"github.com/truewhile/MeBox/internal/model"
	"github.com/truewhile/MeBox/internal/repository"
	"github.com/truewhile/MeBox/internal/service"
)

// newPersonRefreshContainer 建一套带「刮削 + 人员采集」的容器与内存库。
//
// 假 TMDb 同时提供 /movie/{id}（演职员）与 /person/{id}（简介）：手动刷新接口
// 走的就是这两步，测试不需要别的 provider。
func newPersonRefreshContainer(t *testing.T) (*service.Container, *gorm.DB) {
	t.Helper()
	gin.SetMode(gin.TestMode)

	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Content-Type", "application/json")
		switch {
		case r.URL.Path == "/movie/11":
			_, _ = w.Write([]byte(`{
				"id": 11,
				"title": "落库电影",
				"credits": {
					"cast": [{"id": 101, "name": "演员甲", "character": "主角", "order": 0}],
					"crew": [{"id": 201, "name": "导演甲", "job": "Director", "department": "Directing"}]
				}
			}`))
		case r.URL.Path == "/person/101" || r.URL.Path == "/person/201":
			_ = json.NewEncoder(w).Encode(map[string]any{
				"id": 101, "name": "人员", "biography": "简介", "birthday": "1970-01-01",
			})
		default:
			http.NotFound(w, r)
		}
	}))
	t.Cleanup(server.Close)

	cfg := &config.Config{Secrets: config.SecretsConfig{
		TMDbAPIKey:     "test-key",
		TMDbAPIProxy:   server.URL,
		TMDbImageProxy: "https://image.example/t/p",
	}}
	db, err := gorm.Open(sqlite.Open(":memory:"), &gorm.Config{})
	if err != nil {
		t.Fatalf("open sqlite: %v", err)
	}
	// :memory: 每个连接一份库，限成单连接避免查询走到空实例上。
	if sqlDB, err := db.DB(); err == nil {
		sqlDB.SetMaxOpenConns(1)
		t.Cleanup(func() { _ = sqlDB.Close() })
	}
	if err := db.AutoMigrate(&model.Person{}, &model.MediaPerson{}, &model.Media{}, &model.Library{}); err != nil {
		t.Fatalf("migrate: %v", err)
	}
	repos := repository.New(db)
	log := zap.NewNop()
	tmdb := service.NewTMDbProvider(cfg, log, nil)
	persons := service.NewPersonSyncService(cfg, log, repos).SetTMDbProvider(tmdb)
	scraper := service.NewScraperService(cfg, log, repos, tmdb, nil, nil, nil, service.NewHub(log)).
		SetPersonSync(persons)

	return &service.Container{Repo: repos, Scraper: scraper, Persons: persons}, db
}

// TestRefreshMediaPeopleHandlerReturnsStats 覆盖 POST /api/media/:id/people/refresh 的统计返回。
func TestRefreshMediaPeopleHandlerReturnsStats(t *testing.T) {
	svc, db := newPersonRefreshContainer(t)
	media := model.Media{
		LibraryID:    "lib-1",
		Title:        "落库电影",
		Path:         "/media/movies/落库电影.mkv",
		TMDbID:       11,
		ScrapeStatus: "matched",
	}
	if err := db.Create(&media).Error; err != nil {
		t.Fatalf("create media: %v", err)
	}

	w := httptest.NewRecorder()
	c, _ := gin.CreateTestContext(w)
	c.Params = gin.Params{{Key: "id", Value: media.ID}}
	c.Request = httptest.NewRequest(http.MethodPost, "/api/media/"+media.ID+"/people/refresh", nil)
	refreshMediaPeopleHandler(svc)(c)

	if w.Code != http.StatusOK {
		t.Fatalf("status = %d body=%s", w.Code, w.Body.String())
	}
	var payload struct {
		Synced    int `json:"synced"`
		Relations int `json:"relations"`
		Enriched  int `json:"enriched"`
	}
	if err := json.Unmarshal(w.Body.Bytes(), &payload); err != nil {
		t.Fatalf("decode: %v body=%s", err, w.Body.String())
	}
	if payload.Synced != 2 || payload.Relations != 2 || payload.Enriched != 2 {
		t.Fatalf("payload = %#v, want synced=2 relations=2 enriched=2", payload)
	}
}

// TestRefreshMediaPeopleHandlerNotFound 覆盖未知 id 返回 404。
func TestRefreshMediaPeopleHandlerNotFound(t *testing.T) {
	svc, _ := newPersonRefreshContainer(t)

	w := httptest.NewRecorder()
	c, _ := gin.CreateTestContext(w)
	c.Params = gin.Params{{Key: "id", Value: "media-missing"}}
	c.Request = httptest.NewRequest(http.MethodPost, "/api/media/media-missing/people/refresh", nil)
	refreshMediaPeopleHandler(svc)(c)

	if w.Code != http.StatusNotFound {
		t.Fatalf("status = %d, want 404 body=%s", w.Code, w.Body.String())
	}
}

// TestRefreshMediaPeopleHandlerWithoutTMDbID 覆盖没有 tm_db_id 时返回 400。
func TestRefreshMediaPeopleHandlerWithoutTMDbID(t *testing.T) {
	svc, db := newPersonRefreshContainer(t)
	media := model.Media{LibraryID: "lib-1", Title: "没有 id", Path: "/media/movies/no-id.mkv"}
	if err := db.Create(&media).Error; err != nil {
		t.Fatalf("create media: %v", err)
	}

	w := httptest.NewRecorder()
	c, _ := gin.CreateTestContext(w)
	c.Params = gin.Params{{Key: "id", Value: media.ID}}
	c.Request = httptest.NewRequest(http.MethodPost, "/api/media/"+media.ID+"/people/refresh", nil)
	refreshMediaPeopleHandler(svc)(c)

	if w.Code != http.StatusBadRequest {
		t.Fatalf("status = %d, want 400 body=%s", w.Code, w.Body.String())
	}
}
