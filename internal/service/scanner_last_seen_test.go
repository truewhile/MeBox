package service

import (
	"os"
	"path/filepath"
	"testing"
	"time"

	"github.com/truewhile/MeBox/internal/model"
)

// TestScanLibraryRefreshesLastSeenAtOfUnchangedFile 覆盖核心回归：
// 未变化的文件在 ingest 里走快路径（不进 upsert），过去 last_seen_at 因此
// 永远停在首次入库的时刻；扫描收尾必须把它刷新，且不能顺手改 updated_at。
func TestScanLibraryRefreshesLastSeenAtOfUnchangedFile(t *testing.T) {
	sc, repos := newScannerTestEnv(t)
	root := t.TempDir()
	lib := model.Library{Name: "Movies", Path: root, Type: "movie", Enabled: true}
	if err := repos.Library.Create(t.Context(), &lib); err != nil {
		t.Fatal(err)
	}
	file := filepath.Join(root, "Already In Library (2024).mkv")
	if err := os.WriteFile(file, []byte("same-size"), 0o644); err != nil {
		t.Fatal(err)
	}
	if _, err := sc.ScanLibrary(t.Context(), lib.ID); err != nil {
		t.Fatalf("first scan: %v", err)
	}

	// 把两个时间戳压到过去：last_seen_at 用来看是否被刷新，updated_at 用来证明
	// 「刷新 last_seen_at」没有顺带改动「最近更新」排序的依据。
	oldSeen := time.Now().Add(-72 * time.Hour).UTC().Truncate(time.Second)
	oldUpdated := time.Now().Add(-48 * time.Hour).UTC().Truncate(time.Second)
	if err := repos.DB.Model(&model.Media{}).Where("path = ?", file).
		Updates(map[string]any{"last_seen_at": oldSeen, "updated_at": oldUpdated}).Error; err != nil {
		t.Fatalf("seed timestamps: %v", err)
	}

	second, err := sc.ScanLibrary(t.Context(), lib.ID)
	if err != nil {
		t.Fatalf("second scan: %v", err)
	}
	if second.Added != 0 || second.Updated != 0 || second.Skipped != 1 {
		t.Fatalf("second scan = %#v, want the unchanged file to take the fast path", second)
	}

	var media model.Media
	if err := repos.DB.First(&media, "path = ?", file).Error; err != nil {
		t.Fatal(err)
	}
	if media.LastSeenAt == nil || !media.LastSeenAt.After(oldSeen) {
		t.Fatalf("last_seen_at = %v, want it refreshed past %v", media.LastSeenAt, oldSeen)
	}
	if !media.UpdatedAt.Equal(oldUpdated) {
		t.Fatalf("updated_at = %v, want it untouched at %v", media.UpdatedAt, oldUpdated)
	}
}

// TestPruneVanishedRowsRefreshesOnlySeenRows 保证刷新只覆盖本轮真走到的行：
// 同库里没被走到的行（例如按根扫描时属于别的根的行）即使文件还在，也不该被刷新。
func TestPruneVanishedRowsRefreshesOnlySeenRows(t *testing.T) {
	sc, repos := newScannerTestEnv(t)
	root := t.TempDir()
	lib := model.Library{Name: "Movies", Path: root, Type: "movie", Enabled: true}
	if err := repos.Library.Create(t.Context(), &lib); err != nil {
		t.Fatal(err)
	}
	seenFile := filepath.Join(root, "Seen (2024).mkv")
	unseenFile := filepath.Join(root, "Unseen (2024).mkv")
	for _, path := range []string{seenFile, unseenFile} {
		if err := os.WriteFile(path, []byte("payload"), 0o644); err != nil {
			t.Fatal(err)
		}
	}
	rows := []model.Media{
		{Base: model.Base{ID: "seen-row"}, LibraryID: lib.ID, Title: "Seen", Path: seenFile, AvailabilityState: "available"},
		{Base: model.Base{ID: "unseen-row"}, LibraryID: lib.ID, Title: "Unseen", Path: unseenFile, AvailabilityState: "available"},
	}
	for i := range rows {
		if err := repos.DB.Create(&rows[i]).Error; err != nil {
			t.Fatalf("create %s: %v", rows[i].ID, err)
		}
	}
	oldSeen := time.Now().Add(-72 * time.Hour).UTC().Truncate(time.Second)
	if err := repos.DB.Model(&model.Media{}).
		Where("id IN ?", []string{"seen-row", "unseen-row"}).
		Updates(map[string]any{"last_seen_at": oldSeen}).Error; err != nil {
		t.Fatalf("seed last_seen_at: %v", err)
	}

	seen := map[string]struct{}{filepath.Clean(seenFile): {}}
	removed, err := sc.pruneVanishedRows(t.Context(), []vanishedRow{
		{ID: "seen-row", Path: seenFile},
		{ID: "unseen-row", Path: unseenFile},
	}, seen)
	if err != nil {
		t.Fatalf("prune: %v", err)
	}
	if removed != 0 {
		t.Fatalf("removed = %d, want 0 (both files still exist)", removed)
	}

	load := func(id string) model.Media {
		var m model.Media
		if err := repos.DB.First(&m, "id = ?", id).Error; err != nil {
			t.Fatalf("load %s: %v", id, err)
		}
		return m
	}
	touched := load("seen-row")
	if touched.LastSeenAt == nil || !touched.LastSeenAt.After(oldSeen) {
		t.Fatalf("seen row last_seen_at = %v, want refreshed past %v", touched.LastSeenAt, oldSeen)
	}
	untouched := load("unseen-row")
	if untouched.LastSeenAt == nil || !untouched.LastSeenAt.Equal(oldSeen) {
		t.Fatalf("unseen row last_seen_at = %v, want it left at %v", untouched.LastSeenAt, oldSeen)
	}
	// 刷新只碰 last_seen_at：可用状态不受影响。
	if touched.AvailabilityState != "available" || untouched.AvailabilityState != "available" {
		t.Fatalf("availability_state changed: seen=%q unseen=%q",
			touched.AvailabilityState, untouched.AvailabilityState)
	}
}

// TestBackfillMediaLastSeenAt 验证一次性回填：NULL 行取 updated_at（不是
// created_at），已有值不动，且第二次执行幂等返回 0。
func TestBackfillMediaLastSeenAt(t *testing.T) {
	container, db := newCleanupTestContainer(t)
	created := time.Date(2024, 1, 2, 3, 4, 5, 0, time.UTC)
	updated := time.Date(2025, 6, 7, 8, 9, 10, 0, time.UTC)
	existingSeen := time.Date(2025, 7, 8, 9, 10, 11, 0, time.UTC)

	rows := []model.Media{
		{Base: model.Base{ID: "backfill-1", CreatedAt: created, UpdatedAt: updated}, LibraryID: "lib", Title: "示例番剧", Path: "/media/library/show/SHOW-1001.mkv", AvailabilityState: "available"},
		{Base: model.Base{ID: "backfill-2", CreatedAt: created, UpdatedAt: updated}, LibraryID: "lib", Title: "另一部剧", Path: "/media/library/show/SHOW-1002.mkv", AvailabilityState: "available"},
		{Base: model.Base{ID: "backfill-keep", CreatedAt: created, UpdatedAt: updated}, LibraryID: "lib", Title: "已有记录", Path: "/media/library/show/SHOW-1003.mkv", AvailabilityState: "available", LastSeenAt: &existingSeen},
	}
	for i := range rows {
		if err := db.Create(&rows[i]).Error; err != nil {
			t.Fatalf("create %s: %v", rows[i].ID, err)
		}
	}

	filled, err := container.BackfillMediaLastSeenAt(t.Context())
	if err != nil {
		t.Fatalf("backfill: %v", err)
	}
	if filled != 2 {
		t.Fatalf("filled = %d, want 2 (only the NULL rows)", filled)
	}

	load := func(id string) model.Media {
		var m model.Media
		if err := db.First(&m, "id = ?", id).Error; err != nil {
			t.Fatalf("load %s: %v", id, err)
		}
		return m
	}
	for _, id := range []string{"backfill-1", "backfill-2"} {
		m := load(id)
		if m.LastSeenAt == nil {
			t.Fatalf("%s: last_seen_at still NULL", id)
		}
		if !m.LastSeenAt.Equal(updated) {
			t.Fatalf("%s: last_seen_at = %v, want updated_at %v", id, m.LastSeenAt, updated)
		}
		if m.LastSeenAt.Equal(created) {
			t.Fatalf("%s: last_seen_at took created_at %v", id, created)
		}
	}
	if kept := load("backfill-keep"); kept.LastSeenAt == nil || !kept.LastSeenAt.Equal(existingSeen) {
		t.Fatalf("existing last_seen_at overwritten: %v", kept.LastSeenAt)
	}

	// 幂等：标记已写，重跑不再处理。
	filled2, err := container.BackfillMediaLastSeenAt(t.Context())
	if err != nil {
		t.Fatalf("backfill again: %v", err)
	}
	if filled2 != 0 {
		t.Fatalf("second run should be a no-op, filled=%d", filled2)
	}
}
