package service

import (
	"context"
	"strings"

	"go.uber.org/zap"
	"gorm.io/gorm"

	"github.com/truewhile/MeBox/internal/model"
)

func (o *OrganizerService) updateReclassifiedMediaRow(ctx context.Context, oldPath, newPath string, req organizeExistingReclassifyRequest) error {
	if o == nil || o.repo == nil || o.repo.DB == nil {
		return nil
	}
	updates := map[string]any{
		"path": newPath,
	}
	if strings.TrimSpace(req.TargetLibraryID) != "" {
		updates["library_id"] = strings.TrimSpace(req.TargetLibraryID)
	}
	if strings.TrimSpace(req.Title) != "" {
		updates["title"] = strings.TrimSpace(req.Title)
	}
	if req.Year > 0 {
		updates["year"] = req.Year
	}
	if normalizeOrganizeMediaType(req.MediaType) == "movie" {
		updates["season_num"] = 0
		updates["episode_num"] = 0
	} else if req.Season > 0 {
		updates["season_num"] = req.Season
		if req.Episode > 0 {
			updates["episode_num"] = req.Episode
		}
	} else if req.Episode > 0 {
		updates["episode_num"] = req.Episode
	}
	applyReclassifyMatchUpdates(updates, req.MetadataMatch)
	if err := o.repo.DB.WithContext(ctx).Model(&model.Media{}).Where("path = ?", oldPath).Updates(updates).Error; err != nil {
		return err
	}
	// 目录重识别改了 path 与 tm_db_id：按新路径找回行，人员还空着就补采一次。
	if match := req.MetadataMatch; match != nil && match.TMDbID > 0 {
		o.schedulePersonSyncForReclassifiedPath(ctx, newPath)
	}
	return nil
}

func applyReclassifyMatchUpdates(updates map[string]any, match *Match) {
	if updates == nil || match == nil {
		return
	}
	if value := strings.TrimSpace(match.Title); value != "" {
		updates["title"] = value
	}
	if value := strings.TrimSpace(match.OriginalName); value != "" {
		updates["original_name"] = value
	}
	if value := strings.TrimSpace(match.Overview); value != "" {
		updates["overview"] = value
	}
	if value := strings.TrimSpace(match.PosterURL); value != "" {
		updates["poster_url"] = value
	}
	if value := strings.TrimSpace(match.BackdropURL); value != "" {
		updates["backdrop_url"] = value
	}
	if match.Rating > 0 {
		updates["rating"] = match.Rating
	}
	if match.Year > 0 {
		updates["year"] = match.Year
	}
	if value := strings.TrimSpace(match.ReleaseDate); value != "" {
		updates["release_date"] = value
	}
	if match.TMDbID > 0 {
		updates["tm_db_id"] = match.TMDbID
	}
	if match.BangumiID > 0 {
		updates["bangumi_id"] = match.BangumiID
	}
	if value := strings.TrimSpace(match.DoubanID); value != "" {
		updates["douban_id"] = value
	}
	if value := strings.TrimSpace(match.TheTVDBID); value != "" {
		updates["thetvdb_id"] = value
	}
	if len(match.Genres) > 0 {
		updates["genres"] = strings.Join(match.Genres, ",")
	}
	if len(match.Countries) > 0 {
		updates["countries"] = strings.Join(match.Countries, ",")
	}
	if len(match.Languages) > 0 {
		updates["languages"] = strings.Join(match.Languages, ",")
	}
	if match.NSFW {
		updates["nsfw"] = true
	}
	updates["scrape_status"] = "matched"
}

// deleteMediaRowForPath 删除指定路径的 media 行，并在同一事务里清掉附属行。
//
// 整理/改名会把旧路径的行整行删掉、再按新路径重新入库，新旧两行的 ID 不同；
// 只删 media 表会让旧 ID 的演职员、播放历史、收藏全部悬空（这也是媒体库里
// 「每整理一次就多一批孤儿」的来源之一）。删除失败只记日志：整理本身已经
// 完成，回退文件操作比留一行陈旧索引代价更大。
func (o *OrganizerService) deleteMediaRowForPath(ctx context.Context, path string) {
	if o == nil || o.repo == nil || o.repo.DB == nil {
		return
	}
	var ids []string
	if err := o.repo.DB.WithContext(ctx).Unscoped().Model(&model.Media{}).
		Where("path = ?", path).Pluck("id", &ids).Error; err != nil {
		if o.log != nil {
			o.log.Warn("organize delete media row: load ids failed", zap.String("path", path), zap.Error(err))
		}
		return
	}
	if len(ids) == 0 {
		return
	}
	err := o.repo.DB.WithContext(ctx).Transaction(func(tx *gorm.DB) error {
		if err := tx.Unscoped().Where("id IN ?", ids).Delete(&model.Media{}).Error; err != nil {
			return err
		}
		return purgeMediaDependents(ctx, tx, o.log, ids)
	})
	if err != nil && o.log != nil {
		o.log.Warn("organize delete media row failed", zap.String("path", path), zap.Error(err))
	}
}

func (o *OrganizerService) mediaPathExists(ctx context.Context, path string) bool {
	if o == nil || o.repo == nil || o.repo.DB == nil {
		return false
	}
	var count int64
	if err := o.repo.DB.WithContext(ctx).Unscoped().Model(&model.Media{}).Where("path = ?", path).Count(&count).Error; err != nil {
		return false
	}
	return count > 0
}
