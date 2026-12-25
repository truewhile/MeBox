package database

import (
	"path/filepath"
	"strings"
	"testing"

	"github.com/glebarez/sqlite"
	"gorm.io/gorm"
	"gorm.io/gorm/logger"
)

// TestAutoMigrateCreatesMediaTitleLowerIndex 守住「折叠兄弟行查找」的表达式索引。
//
// 背景：Emby 列表折叠多版本时，要为每张卡按版本键反查同组行。库里没有 tm_db_id 的
// 媒体（tm_db_id 为 0 的那类库）会退化成 LOWER(title) = ?。已有的
// idx_media_title_active 建在 title COLLATE NOCASE 上，SQLite 只拿它服务
// `title = ?` 这种写法，不会用于 LOWER(title) 表达式，于是每张卡都要全表扫：
// 实测某 4201 行的库、每页 20 张卡 ≈ 8.4 万行，单页 1.3 秒。
//
// 所以 AutoMigrate 必须建出 (library_id, LOWER(title)) 的表达式索引；一旦漏掉，
// 大库翻页会退回到全表扫，而且没有任何报错，只会变慢。
func TestAutoMigrateCreatesMediaTitleLowerIndex(t *testing.T) {
	db, err := gorm.Open(sqlite.Open(filepath.Join(t.TempDir(), "mebox.db")), &gorm.Config{
		Logger: logger.Default.LogMode(logger.Silent),
	})
	if err != nil {
		t.Fatal(err)
	}
	// 必须在 TempDir 清理之前关掉连接，否则 Windows 上删除库文件会失败。
	if sqlDB, err := db.DB(); err == nil {
		t.Cleanup(func() { _ = sqlDB.Close() })
	}
	if err := AutoMigrate(db); err != nil {
		t.Fatalf("AutoMigrate: %v", err)
	}

	const indexName = "idx_media_library_title_lower_active"
	var definition string
	if err := db.Raw(
		`SELECT COALESCE(sql, '') FROM sqlite_master WHERE type = 'index' AND name = ?`,
		indexName).Scan(&definition).Error; err != nil {
		t.Fatal(err)
	}
	if definition == "" {
		t.Fatalf("AutoMigrate did not create %s", indexName)
	}
	upper := strings.ToUpper(definition)
	if !strings.Contains(upper, "LOWER(") {
		t.Fatalf("%s is not an expression index on LOWER(): %q", indexName, definition)
	}
	if !strings.Contains(upper, "DELETED_AT IS NULL") {
		t.Fatalf("%s lost its partial WHERE clause: %q", indexName, definition)
	}
}

// TestMediaVersionSiblingQueryUsesTitleLowerIndex 证明真正跑的那条 SQL 会走上面那个索引。
//
// 只断言「索引存在」不够：查询里的条件顺序、COLLATE 写法、是否带 deleted_at IS NULL，
// 任何一处不匹配，SQLite 都会悄悄退回扫表。这里直接用与
// internal/service/emby_media_sources.go 中 mediaVersionSiblings 同形的语句看执行计划。
func TestMediaVersionSiblingQueryUsesTitleLowerIndex(t *testing.T) {
	db, err := gorm.Open(sqlite.Open(filepath.Join(t.TempDir(), "mebox.db")), &gorm.Config{
		Logger: logger.Default.LogMode(logger.Silent),
	})
	if err != nil {
		t.Fatal(err)
	}
	if sqlDB, err := db.DB(); err == nil {
		t.Cleanup(func() { _ = sqlDB.Close() })
	}
	if err := AutoMigrate(db); err != nil {
		t.Fatalf("AutoMigrate: %v", err)
	}

	const query = `
SELECT id FROM media
WHERE library_id IN (?)
  AND season_num = 0 AND episode_num = 0 AND episode_fraction = 0
  AND LOWER(title) = ?
  AND is_primary = 1
  AND deleted_at IS NULL`

	var rows []struct {
		Detail string
	}
	if err := db.Raw("EXPLAIN QUERY PLAN "+query, "lib-1", "some title").Scan(&rows).Error; err != nil {
		t.Fatal(err)
	}
	if len(rows) == 0 {
		t.Fatal("EXPLAIN QUERY PLAN returned no rows")
	}
	plan := ""
	for _, r := range rows {
		plan += r.Detail + " | "
	}
	if !strings.Contains(plan, "idx_media_library_title_lower_active") {
		t.Fatalf("sibling lookup does not use the title expression index, plan = %q", plan)
	}
}
