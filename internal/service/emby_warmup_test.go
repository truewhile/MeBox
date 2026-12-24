package service

import (
	"context"
	"fmt"
	"path/filepath"
	"sync"
	"testing"
	"time"

	"github.com/glebarez/sqlite"
	"go.uber.org/zap"
	"gorm.io/gorm"
	"gorm.io/gorm/logger"

	"github.com/truewhile/MeBox/internal/config"
	"github.com/truewhile/MeBox/internal/model"
	"github.com/truewhile/MeBox/internal/repository"
)

// newWarmupTestContainer 造一个最小可用的服务容器：两个在用账号 + 一个非剧集库 + 若干媒体。
func newWarmupTestContainer(t *testing.T) (*Container, []model.User, model.Library) {
	t.Helper()
	// 用文件库而不是 :memory:：SQLite 的内存库是「每连接一个独立实例」，
	// 并发测试会拿到没有表的空库。限 4 个连接，够跑并发的真实路径。
	db, err := gorm.Open(sqlite.Open(filepath.Join(t.TempDir(), "warmup.db")), &gorm.Config{
		Logger: logger.Default.LogMode(logger.Silent),
	})
	if err != nil {
		t.Fatalf("open db: %v", err)
	}
	if sqlDB, derr := db.DB(); derr == nil {
		sqlDB.SetMaxOpenConns(4)
		t.Cleanup(func() { _ = sqlDB.Close() })
	}
	if err := db.AutoMigrate(model.AllModels()...); err != nil {
		t.Fatalf("migrate: %v", err)
	}
	repos := repository.New(db)
	svc := NewEmbyService(&config.Config{}, zap.NewNop(), repos)
	c := &Container{Repo: repos, Emby: svc, Log: zap.NewNop()}
	ctx := t.Context()

	users := make([]model.User, 0, 2)
	for _, name := range []string{"warm-a", "warm-b"} {
		u := model.User{Base: model.Base{ID: "user-" + name}, Username: name, IsActive: true, Role: "admin"}
		if err := db.Create(&u).Error; err != nil {
			t.Fatalf("create user %s: %v", name, err)
		}
		users = append(users, u)
	}
	lib := model.Library{Name: "库A", Path: "/media/a", Type: "movie", Enabled: true}
	if err := repos.Library.Create(ctx, &lib); err != nil {
		t.Fatalf("create library: %v", err)
	}
	for i := 0; i < 30; i++ {
		row := model.Media{
			Base:      model.Base{ID: "warm-media-" + string(rune('a'+i%26)) + string(rune('0'+i/26))},
			LibraryID: lib.ID,
			Title:     "示例" + string(rune('a'+i%26)),
			Path:      "/media/a/" + string(rune('a'+i%26)) + ".mkv",
			Container: "mkv",
		}
		if err := db.Create(&row).Error; err != nil {
			t.Fatalf("create media %d: %v", i, err)
		}
	}
	return c, users, lib
}

// warmupParams 与预热里用的请求形态保持一致。
func warmupParams(userID, libraryID string) ItemsParams {
	return ItemsParams{
		UserID:           userID,
		ParentID:         libraryID,
		Recursive:        true,
		Limit:            20,
		IncludeItemTypes: []string{"Movie", "Series", "Audio", "Video"},
		SortBy:           "DateCreated",
		SortOrder:        "Descending",
	}
}

// TestWarmupCoversEveryUser 验证预热对「每个在用账号」都建了顺序表。
//
// 目标：换账号登录不该再付一次全库扫描。预热选账号的逻辑曾取「最新创建的
// 前 3 个」（而管理员通常最早创建），这里连带把它固定下来。
func TestWarmupCoversEveryUser(t *testing.T) {
	c, users, lib := newWarmupTestContainer(t)
	ctx := t.Context()

	invalidateCollapseIndex(nil)
	t.Cleanup(func() { invalidateCollapseIndex(nil) })

	c.WarmupEmbyCaches(ctx)

	const order = "media.created_at desc"
	for _, u := range users {
		p := warmupParams(u.ID, lib.ID)
		visKey := mediaVisibilityScopeKey(c.Emby.mediaVisibility(ctx, u.ID))
		key := c.Emby.collapseIndexKey(p, order, visKey)
		if _, ok := cachedCollapseIndex(key); !ok {
			t.Fatalf("账号 %s 没有被预热到（顺序表不存在）", u.Username)
		}
	}
}

// TestWarmupConcurrentWithRequests 验证预热与用户请求并发时不出错。
//
// 复核时提到的风险：预热与真实请求会同时打同一批 scope，靠 singleflight 合并。
// 这里在预热跑的同时并发打请求，断言没有错误、返回条数正确。
func TestWarmupConcurrentWithRequests(t *testing.T) {
	c, users, lib := newWarmupTestContainer(t)
	ctx := t.Context()

	var wg sync.WaitGroup
	wg.Add(1)
	go func() {
		defer wg.Done()
		c.WarmupEmbyCaches(ctx)
	}()

	errs := make([]error, 0)
	var mu sync.Mutex
	var wgReq sync.WaitGroup
	for i := 0; i < 8; i++ {
		wgReq.Add(1)
		go func(idx int) {
			defer wgReq.Done()
			p := warmupParams(users[idx%len(users)].ID, lib.ID)
			// 只用库内真实存在的偏移：该库折叠后卡片数有限，
			// 超界的空页是正确行为，不能当成错误。
			p.StartIndex = (idx % 2) * 10
			for j := 0; j < 5; j++ {
				out, err := c.Emby.Items(ctx, p)
				if err != nil {
					mu.Lock()
					errs = append(errs, fmt.Errorf("start=%d: %w", p.StartIndex, err))
					mu.Unlock()
					return
				}
				items, _ := out["Items"].([]map[string]any)
				if len(items) == 0 {
					total := out["TotalRecordCount"]
					mu.Lock()
					errs = append(errs, fmt.Errorf("start=%d 返回空页（total=%v）", p.StartIndex, total))
					mu.Unlock()
					return
				}
			}
		}(i)
	}
	wgReq.Wait()
	wg.Wait()

	if len(errs) > 0 {
		t.Fatalf("并发请求出错 %d 次，首个：%v", len(errs), errs[0])
	}
}

// TestItemsCallerCancelDoesNotPoisonFollowingCalls 验证「调用方中途取消」不会污染后续请求。
//
// 复核时指出：singleflight 里用的是第一个调用方的 ctx，客户端断开可能让等待者一起失败。
// 这里模拟一个立刻取消的调用，然后断言随后的正常调用仍然成功。
func TestItemsCallerCancelDoesNotPoisonFollowingCalls(t *testing.T) {
	c, users, lib := newWarmupTestContainer(t)
	base := t.Context()
	invalidateCollapseIndex(nil)
	t.Cleanup(func() { invalidateCollapseIndex(nil) })

	p := warmupParams(users[0].ID, lib.ID)

	// 先跑一次取消的调用（错不错都行，关键是别 panic、别卡住）。
	dead, cancel := context.WithCancel(base)
	cancel()
	_, _ = c.Emby.Items(dead, p)

	// 随后的正常调用必须成功且返回数据。
	out, err := c.Emby.Items(base, p)
	if err != nil {
		t.Fatalf("取消之后的正常请求失败: %v", err)
	}
	items, _ := out["Items"].([]map[string]any)
	if len(items) == 0 {
		t.Fatalf("取消之后的正常请求返回空")
	}

	// 再压一次：短时间内连续正常调用都应当成功（顺序表已就绪）。
	started := time.Now()
	for i := 0; i < 5; i++ {
		if _, err := c.Emby.Items(base, p); err != nil {
			t.Fatalf("第 %d 次正常请求失败: %v", i, err)
		}
	}
	if cost := time.Since(started); cost > 3*time.Second {
		t.Fatalf("5 次已预热请求耗时 %v，明显退化", cost)
	}
}
