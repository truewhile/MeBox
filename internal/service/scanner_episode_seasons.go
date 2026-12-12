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
//
// 例外是明显不可能的季号（> maxPlausibleSeason）：路径解析不出季号时无法判断
// 正确值，但这种值必是脏数据，归零表示「未识别」，否则脏值永远修不掉。
package service

import (
	"context"
	"path/filepath"
	"regexp"
	"strconv"
	"strings"

	"go.uber.org/zap"

	"github.com/truewhile/MeBox/internal/model"
)

// maxPlausibleSeason 是季号的合理上限：现实中的剧集不存在 50 季以上
// （长寿剧如《辛普森一家》也只到 30 多季），库里出现更大的值必为刮削写偏
// 或导入产生的脏值。
const maxPlausibleSeason = 50

var (
	// seasonFolderNameRE 只匹配单个目录名「Season 01 / Season 1」。从文件所在
	// 目录向上找最近的季目录，避免库根或上层目录里恰好有 "Season 1" 时把整库
	// 都按第一个匹配回正。
	seasonFolderNameRE = regexp.MustCompile(`(?i)^season[\s._-]*(\d{1,2})(?:[\s._-].*)?$`)
	// seasonFileNameRE 匹配文件名里的 SxxEyy（S01E93、s1e5），要求前面是
	// 开头或常见分隔符，降低把 "Series1E01" 误判成季号的概率。
	seasonFileNameRE = regexp.MustCompile(`(?i)(?:^|[\s._-])s(\d{1,2})e\d{1,4}`)
)

// explicitSeasonFromPath 从路径里取显式季号：从文件所在目录向上找最近的
// Season N 目录；没有目录标记时再看文件名 SxxEyy。没有季标记时返回 ok=false。
func explicitSeasonFromPath(path string) (season int, ok bool) {
	path = filepath.Clean(strings.TrimSpace(path))
	if path == "" || path == "." {
		return 0, false
	}
	dir := filepath.Dir(path)
	for {
		base := filepath.Base(dir)
		if m := seasonFolderNameRE.FindStringSubmatch(base); m != nil {
			season, _ = strconv.Atoi(m[1])
			return season, true
		}
		parent := filepath.Dir(dir)
		if parent == dir {
			break
		}
		dir = parent
	}
	if m := seasonFileNameRE.FindStringSubmatch(filepath.Base(path)); m != nil {
		season, _ = strconv.Atoi(m[1])
		return season, true
	}
	return 0, false
}

// reconcileEpisodeSeasons 按路径里的季号修正该库所有剧集行的 season_num，
// 返回被修正的行数。幂等：值相同不产生 UPDATE。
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

	// 同季的行合并成一次 UPDATE，避免几千行时逐行提交。
	idsBySeason := map[int][]string{}
	// 路径解析不出季号、但季号明显不可能是真的行：无法回正，只能归零。
	var implausible []row
	for _, r := range rows {
		season, ok := explicitSeasonFromPath(r.Path)
		if !ok {
			if r.SeasonNum > maxPlausibleSeason {
				implausible = append(implausible, r)
			}
			continue
		}
		if season <= 0 || season == r.SeasonNum {
			continue
		}
		idsBySeason[season] = append(idsBySeason[season], r.ID)
	}

	changed := 0
	for season, ids := range idsBySeason {
		const chunk = 400
		for start := 0; start < len(ids); start += chunk {
			end := start + chunk
			if end > len(ids) {
				end = len(ids)
			}
			res := s.repo.DB.WithContext(ctx).Model(&model.Media{}).
				Where("id IN ?", ids[start:end]).
				Update("season_num", season)
			if res.Error != nil {
				if s.log != nil {
					s.log.Warn("reconcile episode seasons: update failed",
						zap.Int("season", season), zap.Error(res.Error))
				}
				continue
			}
			changed += int(res.RowsAffected)
		}
	}

	// 归零用 UpdateColumn：不刷新 updated_at，下游不必因时间戳变化重新索引。
	// 逐行执行（脏行通常只有个位数），幂等：归零后不再命中上面的阈值判定。
	for _, r := range implausible {
		res := s.repo.DB.WithContext(ctx).Model(&model.Media{}).
			Where("id = ?", r.ID).
			UpdateColumn("season_num", 0)
		if res.Error != nil {
			if s.log != nil {
				s.log.Warn("reconcile episode seasons: zero implausible season failed",
					zap.String("media_id", r.ID), zap.Error(res.Error))
			}
			continue
		}
		if res.RowsAffected == 0 {
			continue
		}
		changed += int(res.RowsAffected)
		if s.log != nil {
			// 不打完整路径：只给 basename，避免日志外泄库目录结构。
			s.log.Info("reconciled implausible season",
				zap.String("media_id", r.ID),
				zap.Int("from", r.SeasonNum),
				zap.Int("to", 0),
				zap.String("file", filepath.Base(r.Path)))
		}
	}

	if changed > 0 && s.log != nil {
		s.log.Info("reconciled episode seasons from path",
			zap.String("library_id", lib.ID), zap.Int("changed", changed))
	}
	return changed
}
