package handler

import (
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"path/filepath"
	"testing"

	"github.com/gin-gonic/gin"
	"github.com/glebarez/sqlite"
	"go.uber.org/zap"
	"gorm.io/gorm"
	"gorm.io/gorm/logger"

	"github.com/truewhile/MeBox/internal/config"
	"github.com/truewhile/MeBox/internal/model"
	"github.com/truewhile/MeBox/internal/repository"
	"github.com/truewhile/MeBox/internal/service"
)

// TestGetMediaHandlerReturnsParts 覆盖详情接口的「共 N 段」数据：
// 同 PartGroup 的分段按段号返回，非主段不出现在列表里但能在这里看到。
func TestGetMediaHandlerReturnsParts(t *testing.T) {
	gin.SetMode(gin.TestMode)
	const secret = "test-secret"

	db, err := gorm.Open(sqlite.Open(":memory:"), &gorm.Config{Logger: logger.Default.LogMode(logger.Silent)})
	if err != nil {
		t.Fatalf("open db: %v", err)
	}
	if err := db.AutoMigrate(model.AllModels()...); err != nil {
		t.Fatalf("migrate: %v", err)
	}
	repos := repository.New(db)
	user := model.User{Base: model.Base{ID: "user-1"}, Username: "viewer", IsActive: true}
	if err := db.Create(&user).Error; err != nil {
		t.Fatalf("create user: %v", err)
	}
	lib := model.Library{Name: "电影", Path: "/media/movies", Type: "movie", Enabled: true}
	if err := repos.Library.Create(t.Context(), &lib); err != nil {
		t.Fatalf("create library: %v", err)
	}
	const group = "fc2-1249328/fc2-1249328"
	rows := []model.Media{
		{Base: model.Base{ID: "part-1"}, LibraryID: lib.ID, Title: "FC2-1249328", Path: "/media/movies/FC2-1249328/FC2-1249328.strm", PartGroup: group, PartIndex: 1},
		{Base: model.Base{ID: "part-2"}, LibraryID: lib.ID, Title: "FC2-1249328", Path: "/media/movies/FC2-1249328/FC2-1249328-cd2.strm", PartGroup: group, PartIndex: 2, IsPrimary: true},
		{Base: model.Base{ID: "part-3"}, LibraryID: lib.ID, Title: "FC2-1249328", Path: "/media/movies/FC2-1249328/FC2-1249328-cd3.strm", PartGroup: group, PartIndex: 3, IsPrimary: true},
	}
	for i := range rows {
		if err := db.Create(&rows[i]).Error; err != nil {
			t.Fatalf("create media: %v", err)
		}
	}
	// default:true 会把零值写成主段，测试里显式把 2、3 段改成非主段。
	if err := db.Model(&model.Media{}).Where("id IN ?", []string{"part-2", "part-3"}).
		Update("is_primary", false).Error; err != nil {
		t.Fatalf("demote parts: %v", err)
	}

	cfg := &config.Config{
		Cache:   config.CacheConfig{CacheDir: filepath.Join(t.TempDir(), "cache")},
		Secrets: config.SecretsConfig{JWTSecret: secret},
	}
	svc := &service.Container{
		Cfg:   cfg,
		Log:   zap.NewNop(),
		Repo:  repos,
		Media: service.NewMediaService(cfg, zap.NewNop(), repos),
	}
	engine := gin.New()
	Register(engine, cfg, zap.NewNop(), svc)

	req := httptest.NewRequest(http.MethodGet, "/api/media/part-1?api_key="+coverTestToken(t, secret, user.ID), nil)
	w := httptest.NewRecorder()
	engine.ServeHTTP(w, req)
	if w.Code != http.StatusOK {
		t.Fatalf("status = %d body=%s", w.Code, w.Body.String())
	}
	var payload struct {
		ID    string `json:"id"`
		Parts []struct {
			ID    string `json:"id"`
			Name  string `json:"name"`
			Path  string `json:"path"`
			Index int    `json:"index"`
		} `json:"parts"`
	}
	if err := json.Unmarshal(w.Body.Bytes(), &payload); err != nil {
		t.Fatalf("decode: %v", err)
	}
	if payload.ID != "part-1" {
		t.Fatalf("media id = %q", payload.ID)
	}
	if len(payload.Parts) != 3 {
		t.Fatalf("parts = %d, want 3 (%s)", len(payload.Parts), w.Body.String())
	}
	for i, part := range payload.Parts {
		if part.Index != i+1 {
			t.Fatalf("parts[%d].index = %d, want %d", i, part.Index, i+1)
		}
		if part.ID == "" || part.Name == "" || part.Path == "" {
			t.Fatalf("parts[%d] = %#v, want id/name/path filled", i, part)
		}
	}
	if payload.Parts[0].ID != "part-1" {
		t.Fatalf("first part id = %q, want part-1", payload.Parts[0].ID)
	}
}
