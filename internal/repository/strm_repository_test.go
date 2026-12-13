package repository

import (
	"context"
	"testing"

	"github.com/glebarez/sqlite"
	"gorm.io/gorm"

	"github.com/truewhile/MeBox/internal/database"
	"github.com/truewhile/MeBox/internal/model"
)

// TestStrmSyncPathUpdatePersistsContentMode 守住 #81 新增的目录级内容模式覆盖：
// Create 走整个结构体、Update 走显式字段 map，两边都必须写入 content_mode，
// 否则编辑同步目录时用户改的内容模式（覆盖全局）永远存不进去，只能继承全局。
func TestStrmSyncPathUpdatePersistsContentMode(t *testing.T) {
	db, err := gorm.Open(sqlite.Open(":memory:"), &gorm.Config{})
	if err != nil {
		t.Fatal(err)
	}
	if err := database.AutoMigrate(db); err != nil {
		t.Fatalf("migrate: %v", err)
	}
	repos := New(db)
	ctx := context.Background()

	// 新建：显式带 content_mode=openlist_direct，确认 Create 能写入。
	row := model.StrmSyncPath{
		Name:        "直链目录",
		Provider:    model.StrmProviderOpenList,
		AccountID:   "acct-1",
		RemotePath:  "/media",
		LocalPath:   "/strm",
		AddPath:     1,
		ContentMode: "openlist_direct",
	}
	if err := repos.StrmSyncPath.Create(ctx, &row); err != nil {
		t.Fatalf("create: %v", err)
	}
	if row.ID == "" {
		t.Fatal("create did not assign id")
	}
	got, err := repos.StrmSyncPath.FindByID(ctx, row.ID)
	if err != nil {
		t.Fatalf("find after create: %v", err)
	}
	if got == nil || got.ContentMode != "openlist_direct" {
		t.Fatalf("create content_mode = %#v, want openlist_direct", got)
	}

	// 编辑：把内容模式改回 mebox_play 并同时改一个其它字段，模拟真实编辑请求
	// （handler strmSyncPathFromReq 会把整个模型带过来，Update 用显式 map 写库）。
	row.ContentMode = "mebox_play"
	row.Name = "改名后的直链目录"
	if err := repos.StrmSyncPath.Update(ctx, &row); err != nil {
		t.Fatalf("update: %v", err)
	}
	got, err = repos.StrmSyncPath.FindByID(ctx, row.ID)
	if err != nil {
		t.Fatalf("find after update: %v", err)
	}
	if got == nil {
		t.Fatal("row disappeared after update")
	}
	if got.Name != "改名后的直链目录" {
		t.Fatalf("name = %q, want 改名后的直链目录（其它字段也被漏写？）", got.Name)
	}
	if got.ContentMode != "mebox_play" {
		t.Fatalf("update content_mode = %q, want mebox_play（Update 漏写 content_mode）", got.ContentMode)
	}

	// 再改回 openlist_direct，确认双向都可持久化，不是单向兜底。
	row.ContentMode = "openlist_direct"
	if err := repos.StrmSyncPath.Update(ctx, &row); err != nil {
		t.Fatalf("update #2: %v", err)
	}
	got, _ = repos.StrmSyncPath.FindByID(ctx, row.ID)
	if got == nil || got.ContentMode != "openlist_direct" {
		t.Fatalf("update #2 content_mode = %#v, want openlist_direct", got)
	}
}
