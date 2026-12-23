package handler

import (
	"encoding/json"
	"image"
	"image/jpeg"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"strings"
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

// writeTagTestPoster 落一张真实 JPEG，供「本地海报内容指纹」用例使用。
func writeTagTestPoster(t *testing.T, path string, width, height int) string {
	t.Helper()
	if err := os.MkdirAll(filepath.Dir(path), 0o750); err != nil {
		t.Fatalf("create dir: %v", err)
	}
	file, err := os.Create(path)
	if err != nil {
		t.Fatalf("create image: %v", err)
	}
	if err := jpeg.Encode(file, image.NewRGBA(image.Rect(0, 0, width, height)), &jpeg.Options{Quality: 60}); err != nil {
		_ = file.Close()
		t.Fatalf("encode image: %v", err)
	}
	if err := file.Close(); err != nil {
		t.Fatalf("close image: %v", err)
	}
	return path
}

// TestEmbyVirtualFoldersLibraryTagFollowsCoverContent 验证
// /Library/VirtualFolders（老式 Views 端点，客户端启动时列库用）的库主图 tag
// 不再是恒定库 ID，而是与 /Views 同一套「库 ID + 成员海报指纹」。
func TestEmbyVirtualFoldersLibraryTagFollowsCoverContent(t *testing.T) {
	gin.SetMode(gin.TestMode)
	db, err := gorm.Open(sqlite.Open(":memory:"), &gorm.Config{})
	if err != nil {
		t.Fatalf("open db: %v", err)
	}
	if err := db.AutoMigrate(model.AllModels()...); err != nil {
		t.Fatalf("migrate: %v", err)
	}
	repos := repository.New(db)
	cfg := &config.Config{}
	cfg.Secrets.JWTSecret = "test-secret-mediafolders"
	log := zap.NewNop()
	tokenSvc := service.NewTokenService(cfg, log, repos)
	authSvc := service.NewAuthService(cfg, log, repos, tokenSvc, service.NewPermissionService(log, repos))
	svc := &service.Container{Repo: repos, Auth: authSvc, Token: tokenSvc, Emby: service.NewEmbyService(cfg, log, repos)}

	user, _, err := authSvc.Register(t.Context(), "foldersuser", "password123")
	if err != nil {
		t.Fatalf("register: %v", err)
	}
	token, err := authSvc.IssueEmbyToken(user)
	if err != nil {
		t.Fatalf("issue token: %v", err)
	}

	lib := &model.Library{Name: "电影", Path: "/media/movies", Type: "movie", Enabled: true}
	if err := db.Create(lib).Error; err != nil {
		t.Fatalf("create lib: %v", err)
	}
	poster := writeTagTestPoster(t, filepath.Join(t.TempDir(), "movie", "poster.jpg"), 1000, 1500)
	media := &model.Media{Base: model.Base{ID: "folders-media-1"}, LibraryID: lib.ID, Title: "大片", Path: "/media/movies/big.mkv", PosterURL: poster}
	if err := db.Create(media).Error; err != nil {
		t.Fatalf("create media: %v", err)
	}

	router := gin.New()
	registerEmbyRoutes(router, cfg.Secrets.JWTSecret, svc)
	req := httptest.NewRequest(http.MethodGet, "/emby/Library/VirtualFolders", nil)
	req.Header.Set("X-Emby-Token", token)
	rec := httptest.NewRecorder()
	router.ServeHTTP(rec, req)
	if rec.Code != http.StatusOK {
		t.Fatalf("VirtualFolders code = %d: %s", rec.Code, rec.Body.String())
	}
	var views []map[string]any
	if err := json.Unmarshal(rec.Body.Bytes(), &views); err != nil {
		t.Fatalf("decode body: %v (%s)", err, rec.Body.String())
	}
	var tag string
	for _, view := range views {
		if view["Id"] != lib.ID {
			continue
		}
		if tags, ok := view["ImageTags"].(map[string]any); ok {
			tag, _ = tags["Primary"].(string)
		}
	}
	if !strings.HasPrefix(tag, lib.ID+"-") {
		t.Fatalf("VirtualFolders ImageTags.Primary = %q, want %q + content fingerprint", tag, lib.ID)
	}
	if got := svc.Emby.LibraryPrimaryImageTag(t.Context(), lib.ID); got != tag {
		t.Fatalf("VirtualFolders tag = %q, but /Views tag = %q", tag, got)
	}
}
