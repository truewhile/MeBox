package service

import (
	"context"

	"go.uber.org/zap"
	"gorm.io/gorm"

	"github.com/truewhile/MeBox/internal/repository"
)

// purgeMediaDependents 删除所有指向指定媒体 ID 的附属行，删除失败时记日志并
// 把错误交给调用方回滚事务。
//
// 删除媒体（无论用户手动删、STRM 指针消失触发硬删、整理/改名替换旧文件，还是
// 整个库被删除）都必须连带清理这些表，否则会留下一批引用不存在媒体的孤儿行。
// 表清单见 repository.mediaDependentsTargets：它把 media_people 也纳进来了，
// 此前漏掉这一张，导致每批扫描都会长出一批演职员孤儿行。
//
// 逐表判存在：测试与精简部署的库可能只迁移了 media 表，缺表时跳过而不是让
// 整次删除失败。日志由调用方决定是否记录（传 nil 表示静默）。
func purgeMediaDependents(ctx context.Context, db *gorm.DB, log *zap.Logger, ids []string) error {
	if err := repository.DeleteMediaDependents(ctx, db, ids); err != nil {
		if log != nil {
			log.Warn("purge media dependents failed", zap.Error(err))
		}
		return err
	}
	return nil
}
