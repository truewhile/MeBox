package service

import (
	"context"
	"strings"

	"go.uber.org/zap"

	"github.com/truewhile/MeBox/internal/model"
)

// mediaPeopleOrphanCleanupSettingKey 标记一次性孤儿清理已完成，避免每次启动
// 都全表扫一遍 media_people。
const mediaPeopleOrphanCleanupSettingKey = "media.media_people_orphan_cleanup_v1_done"

// mediaPeopleOrphanBatchSize 每轮取多少条孤儿行再按主键删除。
const mediaPeopleOrphanBatchSize = 500

// orphanMediaPeopleByMedia 命中「media_id 指向已物理删除的媒体」的关系行。
//
// 用 NOT EXISTS 而不是 LEFT JOIN：media_people.media_id 有索引，每行只探一次；
// 子查询里不写 deleted_at 条件——被软删的 media 行（STRM 改名墓碑、失联待恢复）
// 仍然算存在，它的演职员关系必须保留，等行恢复后继续可用。
const orphanMediaPeopleByMedia = `NOT EXISTS (SELECT 1 FROM media m WHERE m.id = media_people.media_id)`

// orphanMediaPeopleByPerson 命中「person_id 指向已不存在的 person」的关系行。
const orphanMediaPeopleByPerson = `NOT EXISTS (SELECT 1 FROM persons p WHERE p.id = media_people.person_id)`

// CleanupOrphanMediaPeople 一次性清理 media_people 里悬空的关系行。
//
// 历史版本的删媒体路径只清播放历史/收藏/播放列表/探测/分段/刮削任务，
// 漏了 media_people：每次删媒体（扫描发现 STRM 消失、整理改名、整库删除）
// 都会留下若干指向已删媒体的关系行，人物页与「参演作品」列表因此越跑越脏。
// 级联删除（DeleteMedia / deleteMediaByIDs / 整理替换 / 删库）修好之后，
// 这里只负责把历史遗留的孤儿补扫一次。
//
// 幂等：完成后写 setting 标记，重跑直接返回 0。失败只返回错误，由启动序列
// 记 warn，不影响服务可用性。
func (c *Container) CleanupOrphanMediaPeople(ctx context.Context) (int, error) {
	if c == nil || c.Repo == nil || c.Repo.DB == nil {
		return 0, nil
	}
	db := c.Repo.DB
	if !db.Migrator().HasTable(&model.MediaPerson{}) {
		return 0, nil
	}
	if c.Repo.Setting != nil {
		if v, err := c.Repo.Setting.Get(ctx, mediaPeopleOrphanCleanupSettingKey); err == nil && strings.TrimSpace(v) == "true" {
			return 0, nil
		}
	}

	// 精简部署可能没有 persons 表：缺表时只按 media 侧判定，避免整条 SQL 报错。
	condition := orphanMediaPeopleByMedia
	if db.Migrator().HasTable(&model.Person{}) {
		condition = "(" + orphanMediaPeopleByMedia + " OR " + orphanMediaPeopleByPerson + ")"
	}

	removed := 0
	for {
		var ids []string
		if err := db.WithContext(ctx).Unscoped().Model(&model.MediaPerson{}).
			Where(condition).
			Limit(mediaPeopleOrphanBatchSize).
			Pluck("id", &ids).Error; err != nil {
			return removed, err
		}
		if len(ids) == 0 {
			break
		}
		res := db.WithContext(ctx).Unscoped().Where("id IN ?", ids).Delete(&model.MediaPerson{})
		if res.Error != nil {
			return removed, res.Error
		}
		removed += int(res.RowsAffected)
		if res.RowsAffected == 0 {
			// 取到却删不掉说明判定与删除口径不一致，直接收手，别死循环。
			break
		}
	}

	if c.Repo.Setting != nil {
		if err := c.Repo.Setting.Set(ctx, mediaPeopleOrphanCleanupSettingKey, "true"); err != nil && c.Log != nil {
			c.Log.Warn("mark media_people orphan cleanup done failed", zap.Error(err))
		}
	}
	if removed > 0 && c.Log != nil {
		c.Log.Info("removed orphan media_people rows", zap.Int("rows", removed))
	}
	return removed, nil
}
