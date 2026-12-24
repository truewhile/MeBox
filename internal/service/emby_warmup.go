package service

import (
	"context"
	"sort"
	"time"

	"go.uber.org/zap"

	"github.com/truewhile/MeBox/internal/model"
)

// WarmupEmbyCaches 在后台预热 Emby 兼容层的冷启动开销。
//
// 实测（进程刚起、缓存全空，4201 行的库）：
//
//	/Views           约 2.5 s     ← 客户端打开 App 第一屏就要
//	/Items/Counts    约 1.0 s
//	/Persons         约 0.57 s
//	首屏 Latest      约 0.45 s
//	首次进库         1.5–2.4 s    ← 建折叠顺序表
//
// 热起来之后这些都在 5–30 ms。用户不该为「进程刚起」付这几秒。
//
// 调用方必须用 helper.Go 起协程（带 recover）：这里是纯后台优化，
// 任何一处 panic 都不该带崩进程。
func (c *Container) WarmupEmbyCaches(ctx context.Context) {
	if c == nil || c.Emby == nil || c.Repo == nil || c.Repo.User == nil || c.Repo.Library == nil {
		return
	}
	log := c.Log
	if log == nil {
		log = zap.NewNop()
	}
	started := time.Now()

	allUsers, err := c.Repo.User.List(ctx)
	if err != nil {
		log.Warn("warmup: list users failed", zap.Error(err))
		return
	}
	libraries, err := c.Repo.Library.List(ctx)
	if err != nil {
		log.Warn("warmup: list libraries failed", zap.Error(err))
	}

	// 只预热「还在用」的账号：停用、已过期的账号预热没有意义。
	// 排序偏好管理端 + 最近登录 —— User.List 是按创建时间倒序的，
	// 直接取前几个会拿到最新的测试号，而管理员通常是最早创建的那个。
	users := make([]model.User, 0, len(allUsers))
	now := time.Now()
	for _, u := range allUsers {
		if !u.IsActive {
			continue
		}
		if u.ExpiredAt != nil && u.ExpiredAt.Before(now) {
			continue
		}
		users = append(users, u)
	}
	sort.SliceStable(users, func(i, j int) bool {
		ai, aj := users[i].Role == "admin", users[j].Role == "admin"
		if ai != aj {
			return ai
		}
		if users[i].LastLoginAt != nil && users[j].LastLoginAt != nil {
			return users[i].LastLoginAt.After(*users[j].LastLoginAt)
		}
		return users[i].LastLoginAt != nil
	})
	const maxUsers = 2
	if len(users) > maxUsers {
		users = users[:maxUsers]
	}
	if len(users) == 0 {
		log.Info("warmup: no active user, skipped")
		return
	}

	failed := 0
	okSteps := 0
	warm := func(label string, fn func() error) {
		if ctx.Err() != nil {
			return
		}
		if err := fn(); err != nil {
			failed++
			log.Warn("warmup step failed", zap.String("step", label), zap.Error(err))
			return
		}
		okSteps++
	}

	// ① 客户端打开 App 就要的三个接口
	for _, u := range users {
		uid := u.ID
		warm("views", func() error { _, err := c.Emby.Views(ctx, uid); return err })
		warm("counts", func() error { _, err := c.Emby.ItemCounts(ctx, uid); return err })
	}
	warm("persons", func() error { _, err := c.Emby.Persons(ctx, "", 0, 20); return err })

	// ② 各库首屏。
	//
	// 只跑一种请求形态：折叠顺序表的 key 现在只含「解析后的 ORDER BY」，
	// `{Movie,Series,Audio,Video}` 与 `{Movie}` 在同一个库上解析出的 WHERE/ORDER
	// 相同，跑两遍只会得到同一份结果（复核时实测确认），平白多扫一遍全库。
	// 类型集合仍进 key，所以选客户端最常用的混合形态。
	// 客户端实际发来的类型集合有两种常见写法（带 / 不带 Audio）。
	// 它们在同一个库上解析出的 WHERE/ORDER 相同，但类型集合本身进 key，
	// 因此各要一份，否则其中一种客户端永远命中不了。
	typeSets := [][]string{
		{"Movie", "Series", "Audio", "Video"},
		{"Movie", "Series", "Video"},
	}
	for _, lib := range libraries {
		if ctx.Err() != nil {
			break
		}
		if !lib.Enabled {
			continue
		}
		libID, libName := lib.ID, lib.Name
		sets := typeSets
		for _, u := range users {
			uid := u.ID
			for _, types := range sets {
				typesCopy := types
				warm("items:"+libName, func() error {
					_, err := c.Emby.Items(ctx, ItemsParams{
						UserID:           uid,
						ParentID:         libID,
						Recursive:        true,
						Limit:            20,
						IncludeItemTypes: typesCopy,
						SortBy:           "DateCreated",
						SortOrder:        "Descending",
					})
					return err
				})
			}
			warm("latest:"+libName, func() error {
				_, err := c.Emby.LatestItems(ctx, uid, libID, 20)
				return err
			})
		}
		select {
		case <-ctx.Done():
		case <-time.After(50 * time.Millisecond):
		}
	}

	log.Info("emby list caches warmed",
		zap.Int("users", len(users)),
		zap.Int("libraries", len(libraries)),
		zap.Int("ok_steps", okSteps),
		zap.Int("failed_steps", failed),
		zap.Duration("cost", time.Since(started)))
}
