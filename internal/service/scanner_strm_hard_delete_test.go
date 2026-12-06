package service

import (
	"os"
	"path/filepath"
	"testing"

	"go.uber.org/zap"

	"github.com/truewhile/MeBox/internal/config"
	"github.com/truewhile/MeBox/internal/model"
	"github.com/truewhile/MeBox/internal/repository"
)

// 用户删除网盘文件后重新生成 STRM：旧 .strm 指针已经不在磁盘上，扫描必须
// 把这些行硬删除，而不是反复标成「文件失联」继续挂在海报墙上。
func TestScanLibraryHardDeletesVanishedSTRMRows(t *testing.T) {
	root := t.TempDir()
	livePath := filepath.Join(root, "Kept.S01E01.mkv.strm")
	gonePath := filepath.Join(root, "Gone.S01E02.mkv.strm")
	writeTestFile(t, livePath, "https://example.test/kept")

	db := newServiceTestDB(t, &model.Library{}, &model.Media{}, &model.Setting{})
	repos := repository.New(db)
	lib := model.Library{Name: "Anime", Path: root, Type: "anime", Enabled: true}
	if err := repos.Library.Create(t.Context(), &lib); err != nil {
		t.Fatal(err)
	}
	gone := model.Media{
		LibraryID:         lib.ID,
		Title:             "Gone",
		Path:              gonePath,
		Container:         "strm",
		STRMURL:           "https://example.test/gone",
		SeasonNum:         1,
		EpisodeNum:        2,
		ScrapeStatus:      "matched",
		PosterURL:         "https://image.example/poster.jpg",
		AvailabilityState: "available",
	}
	if err := db.Create(&gone).Error; err != nil {
		t.Fatal(err)
	}

	scanner := NewScannerService(&config.Config{}, zap.NewNop(), repos, NewHub(zap.NewNop()), nil, nil)
	res, err := scanner.ScanLibrary(t.Context(), lib.ID)
	if err != nil {
		t.Fatal(err)
	}
	if res.Removed != 1 {
		t.Fatalf("Removed = %d, want 1 (vanished strm hard deleted)", res.Removed)
	}

	var count int64
	if err := db.Unscoped().Model(&model.Media{}).Where("path = ?", gonePath).Count(&count).Error; err != nil {
		t.Fatal(err)
	}
	if count != 0 {
		t.Fatalf("vanished strm rows = %d, want 0", count)
	}
	var kept model.Media
	if err := db.First(&kept, "path = ?", livePath).Error; err != nil {
		t.Fatalf("live strm row should stay: %v", err)
	}
}

// 本地实体文件消失仍然只标记失联：挂载掉线或硬盘临时离线不是「媒体已删除」，
// 保留记录才能在恢复后把 ID 与已刮削元数据原样接回来。
func TestScanLibraryKeepsLocalFileMissingState(t *testing.T) {
	root := t.TempDir()
	gonePath := filepath.Join(root, "Local.Movie.2024.mkv")

	db := newServiceTestDB(t, &model.Library{}, &model.Media{}, &model.Setting{})
	repos := repository.New(db)
	lib := model.Library{Name: "Movies", Path: root, Type: "movie", Enabled: true}
	if err := repos.Library.Create(t.Context(), &lib); err != nil {
		t.Fatal(err)
	}
	gone := model.Media{LibraryID: lib.ID, Title: "Local Movie", Path: gonePath, ScrapeStatus: "matched"}
	if err := db.Create(&gone).Error; err != nil {
		t.Fatal(err)
	}

	scanner := NewScannerService(&config.Config{}, zap.NewNop(), repos, NewHub(zap.NewNop()), nil, nil)
	if _, err := scanner.ScanLibrary(t.Context(), lib.ID); err != nil {
		t.Fatal(err)
	}
	var after model.Media
	if err := db.First(&after, "id = ?", gone.ID).Error; err != nil {
		t.Fatal(err)
	}
	if after.AvailabilityState != "missing" || after.MissingSince == nil {
		t.Fatalf("local vanished file = %#v, want missing state preserved", after)
	}
}

// 硬删除必须连带清掉附属行，否则「继续观看」会留下指向不存在媒体的记录。
func TestRemovePathPurgesDependentRows(t *testing.T) {
	db := newServiceTestDB(t,
		&model.Library{}, &model.Media{}, &model.Setting{},
		&model.PlaybackHistory{}, &model.Favorite{}, &model.MediaProbe{},
	)
	repos := repository.New(db)
	root := t.TempDir()
	lib := model.Library{Name: "Anime", Path: root, Type: "anime", Enabled: true}
	if err := repos.Library.Create(t.Context(), &lib); err != nil {
		t.Fatal(err)
	}
	path := filepath.Join(root, "Show.S01E01.mkv.strm")
	writeTestFile(t, path, "https://example.test/video")
	scanner := NewScannerService(&config.Config{}, zap.NewNop(), repos, NewHub(zap.NewNop()), nil, nil)
	if _, err := scanner.IngestPath(t.Context(), lib.ID, path); err != nil {
		t.Fatal(err)
	}
	var media model.Media
	if err := db.First(&media, "path = ?", path).Error; err != nil {
		t.Fatal(err)
	}
	if err := db.Create(&model.PlaybackHistory{UserID: "u1", MediaID: media.ID}).Error; err != nil {
		t.Fatal(err)
	}
	if err := db.Create(&model.Favorite{UserID: "u1", MediaID: media.ID}).Error; err != nil {
		t.Fatal(err)
	}
	if err := db.Create(&model.MediaProbe{MediaID: media.ID}).Error; err != nil {
		t.Fatal(err)
	}
	if err := os.Remove(path); err != nil {
		t.Fatal(err)
	}
	if removed, err := scanner.RemovePath(t.Context(), path); err != nil || removed != 1 {
		t.Fatalf("RemovePath() removed=%d err=%v, want 1", removed, err)
	}
	for name, target := range map[string]any{
		"playback_histories": &model.PlaybackHistory{},
		"favorites":          &model.Favorite{},
		"media_probes":       &model.MediaProbe{},
	} {
		var count int64
		if err := db.Unscoped().Model(target).Where("media_id = ?", media.ID).Count(&count).Error; err != nil {
			t.Fatal(err)
		}
		if count != 0 {
			t.Fatalf("%s rows = %d, want 0 after hard delete", name, count)
		}
	}
}
