package handler

import (
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"os"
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

type photoRouteEnv struct {
	engine *gin.Engine
	token  string
	media  model.Media
}

// newPhotoRouteEnv 搭一套完整路由（Register），用真实鉴权中间件请求剧照接口。
func newPhotoRouteEnv(t *testing.T, mediaDir string) photoRouteEnv {
	t.Helper()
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
	lib := model.Library{Name: "电影", Path: filepath.Dir(mediaDir), Type: "movie", Enabled: true}
	if err := repos.Library.Create(t.Context(), &lib); err != nil {
		t.Fatalf("create library: %v", err)
	}
	media := model.Media{
		Base:      model.Base{ID: "media-1"},
		LibraryID: lib.ID,
		Title:     "Movie",
		Path:      filepath.Join(mediaDir, "Movie.mkv"),
	}
	if err := db.Create(&media).Error; err != nil {
		t.Fatalf("create media: %v", err)
	}
	if err := os.MkdirAll(mediaDir, 0o755); err != nil {
		t.Fatal(err)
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
	return photoRouteEnv{engine: engine, token: coverTestToken(t, secret, user.ID), media: media}
}

func (env photoRouteEnv) get(t *testing.T, path string) *httptest.ResponseRecorder {
	t.Helper()
	req := httptest.NewRequest(http.MethodGet, path, nil)
	w := httptest.NewRecorder()
	env.engine.ServeHTTP(w, req)
	return w
}

func writePhotoFixture(t *testing.T, dir, name string) string {
	t.Helper()
	full := filepath.Join(dir, name)
	if err := os.MkdirAll(filepath.Dir(full), 0o755); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(full, []byte("jpeg-"+name), 0o644); err != nil {
		t.Fatal(err)
	}
	return full
}

// TestMediaPhotosRouteListsSiblingThenFanart 覆盖列表接口：同目录 <stem>-fanart.jpg
// 排最前，extrafanart 按自然序，URL 指回 /api/media/:id/photos/:index。
func TestMediaPhotosRouteListsSiblingThenFanart(t *testing.T) {
	dir := t.TempDir()
	env := newPhotoRouteEnv(t, dir)
	writePhotoFixture(t, dir, "Movie-fanart.jpg")
	writePhotoFixture(t, filepath.Join(dir, "extrafanart"), "fanart10.jpg")
	writePhotoFixture(t, filepath.Join(dir, "extrafanart"), "fanart2.jpg")

	w := env.get(t, "/api/media/"+env.media.ID+"/photos?api_key="+env.token)
	if w.Code != http.StatusOK {
		t.Fatalf("status = %d body=%s", w.Code, w.Body.String())
	}
	var payload struct {
		Items []struct {
			Name string `json:"name"`
			URL  string `json:"url"`
		} `json:"items"`
	}
	if err := json.Unmarshal(w.Body.Bytes(), &payload); err != nil {
		t.Fatalf("decode: %v", err)
	}
	if len(payload.Items) != 3 {
		t.Fatalf("items = %d, want 3 (%s)", len(payload.Items), w.Body.String())
	}
	wantNames := []string{"Movie-fanart.jpg", "fanart2.jpg", "fanart10.jpg"}
	for i, want := range wantNames {
		if payload.Items[i].Name != want {
			t.Fatalf("items[%d] = %q, want %q", i, payload.Items[i].Name, want)
		}
	}
	wantURL := "/api/media/" + env.media.ID + "/photos/0"
	if payload.Items[0].URL != wantURL {
		t.Fatalf("items[0].url = %q, want %q", payload.Items[0].URL, wantURL)
	}
}

// TestMediaPhotosRouteServesBytesAnd304 覆盖字节接口：Content-Type / ETag /
// Cache-Control 齐全，带 If-None-Match 时走 304。
func TestMediaPhotosRouteServesBytesAnd304(t *testing.T) {
	dir := t.TempDir()
	env := newPhotoRouteEnv(t, dir)
	writePhotoFixture(t, filepath.Join(dir, "extrafanart"), "fanart1.jpg")

	w := env.get(t, "/api/media/"+env.media.ID+"/photos/0?api_key="+env.token)
	if w.Code != http.StatusOK {
		t.Fatalf("status = %d body=%s", w.Code, w.Body.String())
	}
	if ct := w.Header().Get("Content-Type"); ct != "image/jpeg" {
		t.Fatalf("content type = %q, want image/jpeg", ct)
	}
	if cc := w.Header().Get("Cache-Control"); cc == "" {
		t.Fatal("missing Cache-Control")
	}
	etag := w.Header().Get("ETag")
	if etag == "" {
		t.Fatal("missing ETag")
	}
	if w.Body.String() != "jpeg-fanart1.jpg" {
		t.Fatalf("body = %q", w.Body.String())
	}

	req := httptest.NewRequest(http.MethodGet, "/api/media/"+env.media.ID+"/photos/0?api_key="+env.token, nil)
	req.Header.Set("If-None-Match", etag)
	rec := httptest.NewRecorder()
	env.engine.ServeHTTP(rec, req)
	if rec.Code != http.StatusNotModified {
		t.Fatalf("cached status = %d, want 304", rec.Code)
	}
}

// TestMediaPhotosRouteRejectsOutOfRangeAndTraversal 守住「index 只能落在列表里
// 的文件上」：越界、负数、路径穿越、非数字一律 404，且不会读到目录外的文件。
func TestMediaPhotosRouteRejectsOutOfRangeAndTraversal(t *testing.T) {
	dir := t.TempDir()
	env := newPhotoRouteEnv(t, dir)
	writePhotoFixture(t, filepath.Join(dir, "extrafanart"), "fanart1.jpg")
	// 目录里存在、但不在剧照列表里的文件：任何穿越/伪造 index 的写法都不该把它读出来。
	writePhotoFixture(t, dir, "secret.jpg")

	paths := []string{
		"/api/media/" + env.media.ID + "/photos/1",
		"/api/media/" + env.media.ID + "/photos/99",
		"/api/media/" + env.media.ID + "/photos/-1",
		"/api/media/" + env.media.ID + "/photos/..%2F..%2Fsecret.jpg",
		"/api/media/" + env.media.ID + "/photos/0%2F..%2F..%2Fsecret.jpg",
		"/api/media/" + env.media.ID + "/photos/abc",
	}
	for _, path := range paths {
		w := env.get(t, path+"?api_key="+env.token)
		if w.Code != http.StatusNotFound {
			t.Fatalf("%s status = %d, want 404 (body=%s)", path, w.Code, w.Body.String())
		}
		if w.Body.String() == "jpeg-secret.jpg" {
			t.Fatalf("%s leaked a file outside the media directory", path)
		}
	}
}

// TestMediaPhotosRouteEmptyWhenNoFanart 目录里没有剧照时返回空数组（不是 500），
// 前端据此不渲染缩略图条。
func TestMediaPhotosRouteEmptyWhenNoFanart(t *testing.T) {
	dir := t.TempDir()
	env := newPhotoRouteEnv(t, dir)

	w := env.get(t, "/api/media/"+env.media.ID+"/photos?api_key="+env.token)
	if w.Code != http.StatusOK {
		t.Fatalf("status = %d body=%s", w.Code, w.Body.String())
	}
	if got := w.Body.String(); got != "{\"items\":[]}" {
		t.Fatalf("body = %s, want empty items array", got)
	}
}

// TestMediaPhotosRouteRequiresAuth 确认路由挂在鉴权组里。
func TestMediaPhotosRouteRequiresAuth(t *testing.T) {
	dir := t.TempDir()
	env := newPhotoRouteEnv(t, dir)
	w := env.get(t, "/api/media/"+env.media.ID+"/photos")
	if w.Code != http.StatusUnauthorized {
		t.Fatalf("status = %d, want 401", w.Code)
	}
}

// TestMediaPhotosRouteUnknownMedia 不存在的 id 返回 404（与详情接口一致）。
func TestMediaPhotosRouteUnknownMedia(t *testing.T) {
	dir := t.TempDir()
	env := newPhotoRouteEnv(t, dir)
	w := env.get(t, "/api/media/media-missing/photos?api_key="+env.token)
	if w.Code != http.StatusNotFound {
		t.Fatalf("status = %d, want 404", w.Code)
	}
}
