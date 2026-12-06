package service

import (
	"context"

	"go.uber.org/zap"
	"gorm.io/gorm"

	"github.com/truewhile/MeBox/internal/model"
)

// purgeMediaDependents 删除所有指向指定媒体 ID 的附属行。
//
// 删除媒体（无论用户手动删、STRM 指针消失触发硬删，还是网盘目录被清空）
// 都必须连带清理这些表，否则会留下一批引用不存在媒体的孤儿行：
//
//   - playback_histories  →「继续观看」里点进去 404；
//   - favorites           → 收藏页出现空卡片；
//   - playlist_items      → 播放列表里挂着一个空白项；
//   - media_probes        → 探测结果再也读不到对应行；
//   - media_segments / media_segment_fetches → 片头片尾标记悬空；
//   - scrape_tasks        → 刮削队列里留下永远跑不了的任务。
//
// 逐表判存在：测试与精简部署的库可能只迁移了 media 表，缺表时跳过而不是让
// 整次删除失败。日志由调用方决定是否记录（传 nil 表示静默）。
func purgeMediaDependents(ctx context.Context, db *gorm.DB, log *zap.Logger, ids []string) {
	if db == nil || len(ids) == 0 {
		return
	}
	targets := []struct {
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
	}
	for _, target := range targets {
		// 每张表都用新的 Session：GORM 的 Unscoped/Where 会写进链式上下文的
		// Statement，复用同一个 *gorm.DB 连续执行时，后续表可能带着上一张表
		// 遗留的条件，导致删除悄悄失效（漏清收藏就是这种表现）。
		session := db.WithContext(ctx).Unscoped().Session(&gorm.Session{})
		if !session.Migrator().HasTable(target.model) {
			continue
		}
		if err := session.Where("media_id IN ?", ids).Delete(target.model).Error; err != nil && log != nil {
			log.Warn("purge media dependents failed", zap.String("table", target.name), zap.Error(err))
		}
	}
}
