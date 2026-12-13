package repository

import (
	"context"
	"fmt"

	"gorm.io/gorm"

	"github.com/truewhile/MeBox/internal/model"
)

// mediaDependentsBatchSize 限制单条 DELETE 的 IN 参数个数。
//
// SQLite 的变量上限是 32766（旧版本 999），Postgres 是 65535；一个库被整库
// 删除时 media id 动辄上万，不分批就会直接报 "too many SQL variables"。
const mediaDependentsBatchSize = 500

// mediaDependentsTargets 列出所有以 media_id 指向 media 的附属表。
//
// 删 media 必须连带清掉这些行，否则会留下一批引用不存在媒体的孤儿数据：
//
//   - playback_histories         →「继续观看」里点进去 404；
//   - favorites                  → 收藏页出现空卡片；
//   - playlist_items             → 播放列表里挂着一个空白项；
//   - media_probes               → 探测结果再也读不到对应行；
//   - media_segments / media_segment_fetches → 片头片尾标记悬空；
//   - scrape_tasks               → 刮削队列里留下永远跑不了的任务；
//   - media_people               → 演职员关系指向已删除的媒体，人物页与
//     「参演作品」列表越长越脏（每轮扫描都新长一批孤儿）。
//
// 新增以 media_id 关联的表必须登记在这里，漏一张就是一条新的孤儿来源。
func mediaDependentsTargets() []struct {
	model any
	name  string
} {
	return []struct {
		model any
		name  string
	}{
		{&model.PlaybackHistory{}, "playback_histories"},
		{&model.Favorite{}, "favorites"},
		{&model.PlaylistItem{}, "playlist_items"},
		{&model.MediaProbe{}, "media_probes"},
		{&model.MediaSegment{}, "media_segments"},
		{&model.MediaSegmentFetch{}, "media_segment_fetches"},
		{&model.ScrapeTask{}, "scrape_tasks"},
		{&model.MediaPerson{}, "media_people"},
	}
}

// DeleteMediaDependents 删除所有指向给定媒体 ID 的附属行。
//
// db 可以是普通连接，也可以是调用方已经开好的事务；库表缺失时跳过该表而不是
// 让整次删除失败（测试与精简部署可能只迁移了 media 表）。返回第一个失败的表，
// 调用方据此回滚整个事务。
func DeleteMediaDependents(ctx context.Context, db *gorm.DB, ids []string) error {
	if db == nil || len(ids) == 0 {
		return nil
	}
	for start := 0; start < len(ids); start += mediaDependentsBatchSize {
		end := start + mediaDependentsBatchSize
		if end > len(ids) {
			end = len(ids)
		}
		batch := ids[start:end]
		for _, target := range mediaDependentsTargets() {
			// 每张表都用新的 Session：GORM 的 Unscoped/Where 会写进链式上下文
			// 的 Statement，复用同一个 *gorm.DB 连续执行时后续表可能带着上一张
			// 表遗留的条件，导致删除悄悄失效（漏清收藏就是这种表现）。
			session := db.WithContext(ctx).Unscoped().Session(&gorm.Session{})
			if !session.Migrator().HasTable(target.model) {
				continue
			}
			if err := session.Where("media_id IN ?", batch).Delete(target.model).Error; err != nil {
				return fmt.Errorf("purge %s: %w", target.name, err)
			}
		}
	}
	return nil
}

// deleteMediaRowsWithDependents 在一个事务里删除满足条件的 media 行及其附属行。
//
// 先查主键再按主键删：GORM 的批量 Delete 不能带 LIMIT/返回受影响 ID，而附属行
// 只能按 media_id 精确删除。整个流程共用一个事务，删 media 成功、删附属行失败
// 时整体回滚，不会留下「媒体没了、关系还在」的中间态。
func deleteMediaRowsWithDependents(ctx context.Context, db *gorm.DB, where string, args ...any) error {
	if db == nil {
		return nil
	}
	return db.WithContext(ctx).Transaction(func(tx *gorm.DB) error {
		var ids []string
		if err := tx.Unscoped().Model(&model.Media{}).Where(where, args...).Pluck("id", &ids).Error; err != nil {
			return fmt.Errorf("load media ids: %w", err)
		}
		if len(ids) == 0 {
			return nil
		}
		if err := tx.Unscoped().Where(where, args...).Delete(&model.Media{}).Error; err != nil {
			return err
		}
		return DeleteMediaDependents(ctx, tx, ids)
	})
}
