// Package service — 一次性回填 media_people.tmdb_person_id。
//
// 背景：关系行在人员尚未收养 TMDb id 时就已经写入，值为零值 0；此后
// persons.tmdb_person_id 补上了，关系行却没人回写，导致全表恒为 0，且是整数
// 0 而不是 NULL，`IS NULL` 也抓不到，属静默失效。
package service

import (
	"context"
	"strings"

	"go.uber.org/zap"
	"gorm.io/gorm"

	"github.com/truewhile/MeBox/internal/model"
)

const mediaPeopleTMDBBackfillSettingKey = "media.media_people_tmdb_backfill_done"

// BackfillMediaPersonTMDBIDs 把 media_people.tmdb_person_id 从 persons 回填一次，
// 返回被更新的行数。幂等：完成后写 setting 标记，已标记则直接跳过。
func (c *Container) BackfillMediaPersonTMDBIDs(ctx context.Context) (int, error) {
	if c == nil || c.Repo == nil || c.Repo.DB == nil {
		return 0, nil
	}
	if c.Repo.Setting != nil {
		if v, err := c.Repo.Setting.Get(ctx, mediaPeopleTMDBBackfillSettingKey); err == nil && strings.TrimSpace(v) == "true" {
			return 0, nil
		}
	}

	res := c.Repo.DB.WithContext(ctx).Model(&model.MediaPerson{}).
		Where("tmdb_person_id IS NULL OR tmdb_person_id = 0").
		Where("person_id IN (SELECT id FROM persons WHERE tmdb_person_id > 0)").
		Update("tmdb_person_id", gorm.Expr(
			"(SELECT p.tmdb_person_id FROM persons p WHERE p.id = media_people.person_id)"))
	if res.Error != nil {
		return 0, res.Error
	}
	updated := int(res.RowsAffected)

	if c.Repo.Setting != nil {
		if err := c.Repo.Setting.Set(ctx, mediaPeopleTMDBBackfillSettingKey, "true"); err != nil && c.Log != nil {
			c.Log.Warn("mark media_people tmdb backfill done failed", zap.Error(err))
		}
	}
	if updated > 0 && c.Log != nil {
		c.Log.Info("media_people tmdb_person_id backfilled", zap.Int("rows", updated))
	}
	return updated, nil
}
