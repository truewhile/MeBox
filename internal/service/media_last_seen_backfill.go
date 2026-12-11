// Package service — one-time backfill for media.last_seen_at.
//
// last_seen_at 过去只在 upsert 的「新建行」和「missing→available 恢复」两处写入，
// 历史行里因此留了大批 NULL；扫描收尾的刷新只覆盖之后的扫描，存量数据要用一次
// 回填补齐，否则任何依赖「最后看到时间」的排序/清理都会把老库当成从没扫到过。
package service

import (
	"context"
	"strings"

	"go.uber.org/zap"
	"gorm.io/gorm"

	"github.com/truewhile/MeBox/internal/model"
)

// mediaLastSeenBackfillSettingKey marks that the one-time backfill has run.
const mediaLastSeenBackfillSettingKey = "media.last_seen_backfill_v1_done"

// BackfillMediaLastSeenAt 把 last_seen_at IS NULL 的历史行回填为 updated_at。
//
// 为什么取 updated_at 而不是 created_at：created_at 是导入时间，早年间批量导入
// 老库时它和「文件最后一次被扫描看到」没有任何关系，写进去等于撒谎；updated_at
// 至少被每轮 upsert、刮削、人工修改共同推进过，是所有可用字段里离真实值最近的
// 近似。宁可给一个偏旧的近似值，也不要给一个明显错误的导入时间。
//
// 只补 NULL，不动已有值，也不碰 availability_state / missing_since。幂等：
// 成功后写 setting 标记，重跑直接返回 0。
func (c *Container) BackfillMediaLastSeenAt(ctx context.Context) (int, error) {
	if c == nil || c.Repo == nil || c.Repo.DB == nil {
		return 0, nil
	}
	if c.Repo.Setting != nil {
		if v, err := c.Repo.Setting.Get(ctx, mediaLastSeenBackfillSettingKey); err == nil && strings.TrimSpace(v) == "true" {
			return 0, nil
		}
	}

	db := c.Repo.DB.WithContext(ctx)
	filled := 0
	var rows []model.Media
	// 分批按键值游标翻页：每批只做一条 UPDATE ... SET last_seen_at = updated_at，
	// 既不会把整表写锁长时间占住，也不必把 1.4 万行 ID 一次性堆在内存里。
	// 迭代用的链单独构造，更新从 db 重新起链，避免把 Select("id") / 过滤条件
	// 带进 UPDATE 语句。
	err := db.Model(&model.Media{}).
		Select("id").
		Where("last_seen_at IS NULL").
		FindInBatches(&rows, 500, func(_ *gorm.DB, _ int) error {
			ids := make([]string, 0, len(rows))
			for i := range rows {
				ids = append(ids, rows[i].ID)
			}
			if len(ids) == 0 {
				return nil
			}
			// updated_at 只作为源列读取，绝不写回：UpdateColumn 不触发 GORM
			// 的 updated_at 自动填充（否则回填本身就会把整库的 updated_at
			// 抬到当前时间，「最近更新」排序当场失真）。
			res := db.Model(&model.Media{}).
				Where("id IN ?", ids).
				UpdateColumn("last_seen_at", gorm.Expr("updated_at"))
			if res.Error != nil {
				return res.Error
			}
			filled += int(res.RowsAffected)
			return nil
		}).Error
	if err != nil {
		return filled, err
	}

	if c.Repo.Setting != nil {
		if err := c.Repo.Setting.Set(ctx, mediaLastSeenBackfillSettingKey, "true"); err != nil && c.Log != nil {
			c.Log.Warn("mark media last_seen backfill done failed", zap.Error(err))
		}
	}
	if filled > 0 && c.Log != nil {
		c.Log.Info("media last_seen_at backfilled", zap.Int("media_count", filled))
	}
	return filled, nil
}
