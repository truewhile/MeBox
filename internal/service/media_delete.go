package service

import (
	"context"
	"errors"
	"os"
	"strings"

	"go.uber.org/zap"
	"gorm.io/gorm"

	"github.com/truewhile/MeBox/internal/model"
)

// DeleteMedia removes a media row from the library index.
// When deleteFiles is true and the path is a local filesystem file, the media
// file and its sidecar NFO are also removed. cloud:// paths are never touched on disk.
//
// 删除是硬删除，并连带清掉播放历史、收藏、播放列表项、探测结果等附属行：
// 只删 media 表会留下一批引用不存在媒体的孤儿数据（「继续观看」点进去 404、
// 收藏页出现空卡片）。
func (s *MediaService) DeleteMedia(ctx context.Context, id string, deleteFiles bool) error {
	var media model.Media
	err := s.repo.DB.WithContext(ctx).Where("id = ?", id).First(&media).Error
	if err != nil {
		if errors.Is(err, gorm.ErrRecordNotFound) {
			return nil
		}
		return err
	}

	if deleteFiles {
		if err := deleteLocalMediaFiles(s.log, media.Path); err != nil {
			return err
		}
	}

	// 删 media 行与删附属行必须共用一个事务：先删 media 再单独删关系时，
	// 中间任何一步失败都会留下指向不存在媒体的孤儿行（media_people 就是这么
	// 一批批长出来的）。
	err = s.repo.DB.WithContext(ctx).Transaction(func(tx *gorm.DB) error {
		if err := tx.Unscoped().Where("id = ?", id).Delete(&model.Media{}).Error; err != nil {
			return err
		}
		return purgeMediaDependents(ctx, tx, s.log, []string{id})
	})
	if err == nil {
		s.invalidateMediaCache(ctx)
	}
	return err
}

func deleteLocalMediaFiles(log *zap.Logger, path string) error {
	path = strings.TrimSpace(path)
	if path == "" {
		return nil
	}
	if strings.HasPrefix(strings.ToLower(path), "cloud://") {
		if log != nil {
			log.Info("skip local file delete for cloud media path", zap.String("path", path))
		}
		return nil
	}
	if err := removeMediaAndNFO(path); err != nil {
		if errors.Is(err, os.ErrNotExist) {
			return nil
		}
		return err
	}
	return nil
}
