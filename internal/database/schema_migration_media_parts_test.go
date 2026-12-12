package database

import (
	"path/filepath"
	"testing"
	"time"

	"github.com/glebarez/sqlite"
	"gorm.io/gorm"
	"gorm.io/gorm/logger"
)

// legacyMediaRow 是加多段字段之前的 media 表形状：只有存量升级路径要用，
// 用来复现「老库跑新版本」这一步。
type legacyMediaRow struct {
	ID           string `gorm:"primaryKey;type:varchar(36)"`
	CreatedAt    time.Time
	UpdatedAt    time.Time
	DeletedAt    gorm.DeletedAt `gorm:"index"`
	LibraryID    string         `gorm:"index;size:36"`
	Title        string         `gorm:"size:255;not null"`
	Path         string         `gorm:"size:1024;not null"`
	Availability string         `gorm:"size:16;not null;default:available"`
}

func (legacyMediaRow) TableName() string { return "media" }

// TestAutoMigrateBackfillsMediaPartColumns 守住迁移安全：新版本加列后，存量行
// 必须是 is_primary=1 / part_index>=1 —— 否则不重扫的库会在列表里凭空少掉
// 所有条目（它们会被当成「分段」隐藏）。
func TestAutoMigrateBackfillsMediaPartColumns(t *testing.T) {
	db, err := gorm.Open(sqlite.Open(filepath.Join(t.TempDir(), "mebox.db")), &gorm.Config{
		Logger: logger.Default.LogMode(logger.Silent),
	})
	if err != nil {
		t.Fatal(err)
	}
	if sqlDB, err := db.DB(); err == nil {
		t.Cleanup(func() { _ = sqlDB.Close() })
	}
	// 先造一个「老库」：只有旧字段，插入两条存量行。
	if err := db.AutoMigrate(&legacyMediaRow{}); err != nil {
		t.Fatalf("migrate legacy media: %v", err)
	}
	rows := []legacyMediaRow{
		{ID: "legacy-1", LibraryID: "lib-1", Title: "老片 A", Path: "/media/a.mkv"},
		{ID: "legacy-2", LibraryID: "lib-1", Title: "老片 B", Path: "/media/b.mkv"},
	}
	for i := range rows {
		if err := db.Create(&rows[i]).Error; err != nil {
			t.Fatalf("seed legacy row: %v", err)
		}
	}

	// 新版本启动：AutoMigrate 加列 + ensureMediaPartColumns 兜底。
	if err := AutoMigrate(db); err != nil {
		t.Fatalf("AutoMigrate: %v", err)
	}

	var got []struct {
		ID        string
		IsPrimary bool
		PartIndex int
	}
	if err := db.Raw(`SELECT id, is_primary, part_index FROM media ORDER BY id`).Scan(&got).Error; err != nil {
		t.Fatal(err)
	}
	if len(got) != 2 {
		t.Fatalf("rows = %d, want 2", len(got))
	}
	for _, row := range got {
		if !row.IsPrimary {
			t.Fatalf("row %s is_primary = false after migration; 存量条目会被列表隐藏", row.ID)
		}
		if row.PartIndex < 1 {
			t.Fatalf("row %s part_index = %d, want >= 1", row.ID, row.PartIndex)
		}
	}
}
