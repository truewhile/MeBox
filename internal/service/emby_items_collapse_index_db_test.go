package service

import (
	"path/filepath"
	"testing"

	"github.com/glebarez/sqlite"
	"go.uber.org/zap"
	"gorm.io/gorm"
	"gorm.io/gorm/logger"

	"github.com/truewhile/MeBox/internal/config"
	"github.com/truewhile/MeBox/internal/model"
	"github.com/truewhile/MeBox/internal/repository"
)

// TestCollapseIndexPersistsAcrossRestart 守住「顺序表落库」这件事。
//
// 动机：顺序表只能靠扫全库算出来（4201 行的库约 1.4 秒）。只放内存时，
// 进程重启或 2 分钟 TTL 过期后，每个库的第一次打开都要重算一次，用户感知为
// 「进库卡一下」。落库之后，同样的顺序表按 position 读回即可，
// 本条用例模拟「算完 → 内存丢失（重启）→ 仍能读回且顺序不变 → 清理后读不到」。
func TestCollapseIndexPersistsAcrossRestart(t *testing.T) {
	db, err := gorm.Open(sqlite.Open(filepath.Join(t.TempDir(), "mebox.db")), &gorm.Config{
		Logger: logger.Default.LogMode(logger.Silent),
	})
	if err != nil {
		t.Fatal(err)
	}
	if sqlDB, derr := db.DB(); derr == nil {
		t.Cleanup(func() { _ = sqlDB.Close() })
	}
	if err := db.AutoMigrate(&model.EmbyCollapseIndex{}); err != nil {
		t.Fatalf("AutoMigrate: %v", err)
	}

	svc := NewEmbyService(&config.Config{}, zap.NewNop(), repository.New(db))
	ctx := t.Context()

	want := []string{"m-3", "m-1", "m-2"}
	svc.saveCollapseIndex(ctx, "scope-restart", "lib-1", want)

	// 模拟进程重启：内存里的顺序表全部丢弃。
	invalidateCollapseIndex(nil)
	if _, ok := cachedCollapseIndex("scope-restart"); ok {
		t.Fatal("内存缓存应当已清空")
	}

	got, ok := svc.loadCollapseIndex(ctx, "scope-restart")
	if !ok {
		t.Fatal("重启后应当能从数据库读回顺序表")
	}
	if len(got) != len(want) {
		t.Fatalf("读回 %d 条，期望 %d 条", len(got), len(want))
	}
	for i := range want {
		if got[i] != want[i] {
			t.Fatalf("第 %d 位是 %q，期望 %q（顺序必须与建表时一致）", i, got[i], want[i])
		}
	}

	// 重复保存同一 scope 不应产生重复行。
	svc.saveCollapseIndex(ctx, "scope-restart", "lib-1", want)
	again, _ := svc.loadCollapseIndex(ctx, "scope-restart")
	if len(again) != len(want) {
		t.Fatalf("重复保存后读回 %d 条，期望 %d 条（应先删后写）", len(again), len(want))
	}

	// 扫描/删除触发的清理必须让旧顺序表整体失效。
	purgeCollapseIndexDB(ctx, db)
	if _, ok := svc.loadCollapseIndex(ctx, "scope-restart"); ok {
		t.Fatal("purge 之后仍然读到了顺序表")
	}
}
