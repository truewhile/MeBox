// Package service — 扫描收尾用路径回正季号。
//
// 背景：刮削阶段如果按远端（TMDb / TVDB）的季划分回写，可能把同一批
// 「Season 1 / S01Exx」的文件拆到别的季（实测同一部剧里 12 集变成 season 3，
// 其余仍是 1），而增量扫描不重算季集，错误会永久残留，用户会看到磁盘上
// 根本不存在的「第 3 季」。
//
// 磁盘路径（Season 文件夹与 SxxEyy）是本地事实，因此扫描收尾时按路径回正
// season_num。只认路径里显式写出的季号：没有季标记（例如只有「第 5 集」）的
// 文件保持原值，避免把特典 / 无季目录误改。
package service

import (
	"context"
	"regexp"
	"strings"

	"go.uber.org/zap"

	"github.com/truewhile/MeBox/internal/model"
)

var (
	// seasonFolderRE 匹配「Season 01 / Season 1」这种季文件夹。
	seasonFolderRE = regexp.MustCompile(`(?i)[\\/]season[\s._-]*(\d{1,2})[\\/]`)
	// seasonFileNameRE 匹配文件名里的 SxxEyy（S01E93、s1e5）。
	seasonFileNameRE = regexp.MustCompile(`(?i)[\\/][^\\/]*?s(\d{1,2})e\d{1,4}[^\\/]*$`)
)

// explicitSeasonFromPath 从路径里取显式季号：先看季文件夹，再看文件名 SxxEyy。
// 没有季标记时返回 ok=false。
func explicitSeasonFromPath(path string) (season int, ok bool) {
	path = strings.TrimSpace(path)
	if path == "" {
		return 0, false
	}
	if m := seasonFolderRE.FindStringSubmatch(path); m != nil {
		return parseSmallInt(m[1]), true
	}
	if m := seasonFileNameRE.FindStringSubmatch(path); m != nil {
		return parseSmallInt(m[1]), true
	}
	return 0, false
}

func parseSmallInt(raw string) int {
	n := 0
	for _, r := range raw {
		if r < '0' || r > '9' {
			return 0
		}
		n = n*10 + int(r-'0')
	}
	return n
}

// reconcileEpisodeSeasons 按路径里的季号修正该库所有剧集行的 season_num，
// 返回被修正的行数。幂等：值相同不产生 UPDATE，且不刷新 updated_at。
func (s *ScannerService) reconcileEpisodeSeasons(ctx context.Context, lib *model.Library) int {
	if s == nil || s.repo == nil || lib == nil || strings.TrimSpace(lib.ID) == "" {
		return 0
	}

	type row struct {
		ID        string
		Path      string
		SeasonNum int
	}
	var rows []row
	if err := s.repo.DB.WithContext(ctx).Model(&model.Media{}).
		Select("id, path, season_num").
		Where("library_id = ? AND episode_num > 0", lib.ID).
		Find(&rows).Error; err != nil {
		if s.log != nil {
			s.log.Warn("reconcile episode seasons: list rows failed",
				zap.String("library_id", lib.ID), zap.Error(err))
		}
		return 0
	}

	changed := 0
	for _, r := range rows {
		season, ok := explicitSeasonFromPath(r.Path)
		if !ok || season <= 0 || season == r.SeasonNum {
			continue
		}
		if err := s.repo.DB.WithContext(ctx).Model(&model.Media{}).
			Where("id = ?", r.ID).
			UpdateColumn("season_num", season).Error; err != nil {
			if s.log != nil {
				s.log.Warn("reconcile episode seasons: update failed",
					zap.String("media_id", r.ID), zap.Int("season", season), zap.Error(err))
			}
			continue
		}
		changed++
	}
	if changed > 0 && s.log != nil {
		s.log.Info("reconciled episode seasons from path",
			zap.String("library_id", lib.ID), zap.Int("changed", changed))
	}
	return changed
}
