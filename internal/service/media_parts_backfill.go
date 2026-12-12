// Package service — 升级后的一次性多段归组回填。
package service

import (
	"context"
	"strings"

	"go.uber.org/zap"
)

const mediaPartsBackfillSettingKey = "media.parts_backfill_v1_done"

// BackfillMediaParts 给存量库补算 part_group / part_index / is_primary。
//
// 新版本第一次启动时，旧库已经有的 cd2/Part2 行不会凭空拥有归组字段；如果
// 用户不主动扫描，列表和 Emby 会一直看到重复条目。这里逐个库跑一遍与扫描
// 收尾相同的归组计算，完成后写 setting 标记，之后启动直接跳过。
func (c *Container) BackfillMediaParts(ctx context.Context) (int, error) {
	if c == nil || c.Repo == nil || c.Repo.Library == nil || c.Scan == nil {
		return 0, nil
	}
	if c.Repo.Setting != nil {
		if value, err := c.Repo.Setting.Get(ctx, mediaPartsBackfillSettingKey); err == nil && strings.TrimSpace(value) == "true" {
			return 0, nil
		}
	}
	libraries, err := c.Repo.Library.List(ctx)
	if err != nil {
		return 0, err
	}
	updated := 0
	for i := range libraries {
		updated += c.Scan.reconcileMediaParts(ctx, &libraries[i])
	}
	if c.Repo.Setting != nil {
		if err := c.Repo.Setting.Set(ctx, mediaPartsBackfillSettingKey, "true"); err != nil && c.Log != nil {
			c.Log.Warn("mark media parts backfill done failed", zap.Error(err))
		}
	}
	if updated > 0 && c.Log != nil {
		c.Log.Info("media parts backfilled", zap.Int("rows", updated))
	}
	return updated, nil
}
