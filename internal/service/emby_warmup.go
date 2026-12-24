package service

import (
	"context"
	"time"

	"go.uber.org/zap"
)

// WarmupEmbyCaches 在后台预热 Emby 兼容层的冷启动开销。
//
// 实测（进程刚起、缓存全空，4201 行的库）：
//
//	/Views           约 2.5 s     ← 客户端打开 App 第一屏就要
//	/Items/Counts    约 1.0 s
//	首屏 Latest      约 0.45 s
//	首次进库         1.5–2.4 s    ← 建折叠顺序表
//
// 热起来之后这些都在 5–30 ms。用户不该为「进程刚起」付这几秒，所以启动后在
// 后台按「最可能被先打开」的顺序跑一遍：先 Views / Counts，再各库首屏。
//
// 设计约束：
//   - 全部串行执行，避免与用户请求抢 CPU；每个库之间让出 50 ms。
//   - 用独立的超时 context，与任何请求无关；单步失败只记日志不中断。
//   - 用户多于 3 个时只预热前 3 个（多为管理员账号，其余靠懒加载）。
func (c *Container) WarmupEmbyCaches(ctx context.Context) {
	if c == nil || c.Emby == nil || c.Repo == nil {
		return
	}
	log := c.Log
	if log == nil {
		log = zap.NewNop()
	}
	started := time.Now()

	users, err := c.Repo.User.List(ctx)
	if err != nil {
		log.Warn("warmup: list users failed", zap.Error(err))
		return
	}
	libraries, err := c.Repo.Library.List(ctx)
	if err != nil {
		log.Warn("warmup: list libraries failed", zap.Error(err))
	}

	const maxUsers = 3
	if len(users) > maxUsers {
		users = users[:maxUsers]
	}

	// ① 客户端打开 App 就要的两个接口
	for _, u := range users {
		if ctx.Err() != nil {
			return
		}
		if _, err := c.Emby.Views(ctx, u.ID); err != nil {
			log.Warn("warmup: views failed", zap.String("user", u.ID), zap.Error(err))
		}
		if _, err := c.Emby.ItemCounts(ctx, u.ID); err != nil {
			log.Warn("warmup: item counts failed", zap.String("user", u.ID), zap.Error(err))
		}
	}

	// ② 各库首屏：两种最常见的请求形态，分别覆盖「混合类型」与「单一 Movie」
	//    —— 它们对应不同的折叠顺序表 scope，各要建一份。
	shapes := [][]string{
		{"Movie", "Series", "Audio", "Video"},
		{"Movie"},
	}
	for _, lib := range libraries {
		if ctx.Err() != nil {
			return
		}
		for _, u := range users {
			for _, types := range shapes {
				params := ItemsParams{
					UserID:           u.ID,
					ParentID:         lib.ID,
					Recursive:        true,
					Limit:            20,
					IncludeItemTypes: types,
					SortBy:           "DateCreated",
					SortOrder:        "Descending",
				}
				if _, err := c.Emby.Items(ctx, params); err != nil {
					log.Warn("warmup: items failed",
						zap.String("library", lib.Name), zap.Error(err))
				}
			}
			if _, err := c.Emby.LatestItems(ctx, u.ID, lib.ID, 20); err != nil {
				log.Warn("warmup: latest failed", zap.String("library", lib.Name), zap.Error(err))
			}
		}
		select {
		case <-ctx.Done():
			return
		case <-time.After(50 * time.Millisecond):
		}
	}

	log.Info("emby list caches warmed",
		zap.Int("users", len(users)),
		zap.Int("libraries", len(libraries)),
		zap.Duration("cost", time.Since(started)))
}
