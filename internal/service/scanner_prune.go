package service

import (
	"context"
	"errors"
	"os"
	"path/filepath"
	"strings"
	"time"

	"go.uber.org/zap"

	"github.com/truewhile/MeBox/internal/model"
)

// vanishedMediaAction 是一条「磁盘上已确认不存在」的媒体行该怎么处置。
//
// 判定只依赖两个事实：这条行是不是 .strm 指针，以及它是不是一次改名
// （同名的另一种 keep_ext 形式仍在磁盘上）。
type vanishedMediaAction int

const (
	// vanishedKeepMissing：本地实体文件（.mkv/.mp4…）消失。可能是挂载没挂上、
	// 硬盘临时离线，保留记录并标记失联，等文件回来时能原样恢复 ID 与元数据。
	vanishedKeepMissing vanishedMediaAction = iota
	// vanishedSoftDelete：STRM 改名（foo.strm <-> foo.mkv.strm）。落一条软删除
	// 墓碑，让后续 ingest 能继承 ID 与已刮削元数据（fsnotify 可能先送 Remove）。
	vanishedSoftDelete
	// vanishedHardDelete：STRM 指针消失且没有改名兄弟文件。STRM 只是网盘文件的
	// 代指，指针被删即这部媒体已从库中移除，硬删除，不留幽灵条目。
	vanishedHardDelete
)

func vanishedActionForPath(path string, exactMatch bool) vanishedMediaAction {
	if exactMatch && liveSTRMPathAlias(path) {
		return vanishedSoftDelete
	}
	if isSTRMMediaPath(path) {
		return vanishedHardDelete
	}
	return vanishedKeepMissing
}

// RemovePath 处理从磁盘上确认消失的路径。
//
// 处置分三种，见 vanishedMediaAction：STRM 改名落墓碑、STRM 指针消失直接硬删、
// 本地实体文件消失仅标记失联。目录整体消失时，子树下的每一行按同一规则分别判定。
func (s *ScannerService) RemovePath(ctx context.Context, path string) (int64, error) {
	if _, err := os.Stat(path); err == nil {
		return 0, nil // still exists; nothing to remove
	} else if !errors.Is(err, os.ErrNotExist) {
		// Permission, I/O, and mount errors are not evidence that a file was
		// removed. Preserve records until the path can be inspected reliably.
		return 0, nil
	}
	// 目录整体消失（删除/改名离开）：连同其子树下的媒体行一并移除。
	// 此前只删 path 精确匹配的行——目录本身通常没有 media 行，导致目录
	// 改名后旧子树记录全部失联，只有全量扫描才能修复。
	prefix := filepath.Clean(path) + string(filepath.Separator)
	var rows []struct {
		ID   string
		Path string
	}
	if err := s.repo.DB.WithContext(ctx).Model(&model.Media{}).
		Select("id, path").
		Where("path = ? OR path LIKE ?", path, prefix+"%").
		Find(&rows).Error; err != nil {
		return 0, err
	}
	softIDs := make([]string, 0, len(rows))
	missingIDs := make([]string, 0, len(rows))
	hardIDs := make([]string, 0, len(rows))
	for _, row := range rows {
		// LIKE 里的 % _ 是通配符（候选集只会偏大），用 Go 前缀精确过滤，
		// 避免对含 % / _ 的路径误删。
		if row.Path != path && !strings.HasPrefix(filepath.Clean(row.Path), prefix) {
			continue
		}
		switch vanishedActionForPath(row.Path, row.Path == path) {
		case vanishedSoftDelete:
			softIDs = append(softIDs, row.ID)
		case vanishedHardDelete:
			hardIDs = append(hardIDs, row.ID)
		default:
			missingIDs = append(missingIDs, row.ID)
		}
	}
	var removed int64
	if len(softIDs) > 0 {
		res := s.repo.DB.WithContext(ctx).
			Where("id IN ?", softIDs).
			Delete(&model.Media{})
		if res.Error != nil {
			return removed, res.Error
		}
		removed += res.RowsAffected
	}
	if len(hardIDs) > 0 {
		count, err := s.deleteMediaByIDs(ctx, hardIDs, true)
		if err != nil {
			return removed, err
		}
		removed += count
	}
	if len(missingIDs) > 0 {
		count, err := s.markMediaMissingByIDs(ctx, missingIDs)
		if err != nil {
			return removed, err
		}
		removed += count
	}
	if removed > 0 {
		s.invalidateMediaCache(ctx)
	}
	if len(softIDs) > 0 {
		s.purgeExpiredSTRMTombstones(ctx)
	}
	return removed, nil
}

const strmRenameTombstoneRetention = 7 * 24 * time.Hour

// purgeExpiredSTRMTombstones keeps the soft-delete grace period bounded.
// It is deliberately restricted to deleted media rows under a STRM alias
// workflow; ordinary missing files retain their metadata for recovery.
func (s *ScannerService) purgeExpiredSTRMTombstones(ctx context.Context) {
	cutoff := time.Now().Add(-strmRenameTombstoneRetention)
	if err := s.repo.DB.WithContext(ctx).Unscoped().
		Where("deleted_at IS NOT NULL AND deleted_at < ? AND path LIKE ?", cutoff, "%.strm").
		Delete(&model.Media{}).Error; err != nil && s.log != nil {
		s.log.Warn("purge expired STRM rename tombstones failed", zap.Error(err))
	}
}

// vanishedRow 是全量扫描收尾阶段需要的两个字段：判定规则只看路径，
// 删除只需要 ID。
type vanishedRow struct {
	ID   string
	Path string
}

func (s *ScannerService) pruneMissingMedia(ctx context.Context, libraryID string, seen map[string]struct{}) (int64, error) {
	// 只取 id/path，并把删除按批提交：此前整表载入完整 Media 结构体、
	// 每行一条 DELETE，大库 prune 既费内存又长期占用写锁。
	var rows []vanishedRow
	if err := s.repo.DB.WithContext(ctx).
		Model(&model.Media{}).
		Select("id, path").
		Where("library_id = ?", libraryID).
		Find(&rows).Error; err != nil {
		return 0, err
	}
	return s.pruneVanishedRows(ctx, rows, seen)
}

func (s *ScannerService) pruneMissingMediaForRoot(ctx context.Context, libraryID, rootID, rootPath string, seen map[string]struct{}) (int64, error) {
	var rows []struct {
		ID            string
		Path          string
		LibraryRootID string
	}
	q := s.repo.DB.WithContext(ctx).
		Model(&model.Media{}).
		Select("id, path, library_root_id").
		Where("library_id = ? AND path NOT LIKE ?", libraryID, "cloud://%")
	if strings.TrimSpace(rootID) != "" {
		q = q.Where("library_root_id = ? OR library_root_id = '' OR library_root_id IS NULL", rootID)
	}
	if err := q.Find(&rows).Error; err != nil {
		return 0, err
	}
	filtered := make([]vanishedRow, 0, len(rows))
	for _, row := range rows {
		// 归属未知的历史行只能按路径前缀认领，避免把别的根的媒体算到这次扫描里。
		if row.LibraryRootID == "" && !pathBelongsToRoot(row.Path, rootPath) {
			continue
		}
		filtered = append(filtered, vanishedRow{ID: row.ID, Path: row.Path})
	}
	return s.pruneVanishedRows(ctx, filtered, seen)
}

// 保护性判断：整轮扫描一个视频都没见到，但库里还留着足够多的行。
//
// STRM 判定「文件不存在」只依赖 os.Stat，而 Docker 的 bind mount 掉线时
// 容器内的 /media 会退化成一个空目录——根路径 stat 成功、walk 一个文件都
// 走不到，看起来和「用户把库里所有 STRM 都删了」完全一样。硬删除不可逆，
// 所以遇到「空根」就整轮跳过收尾，等挂载恢复后下一轮扫描自然会收尾。
//
// 小库（少于 vanishGuardMinBulkCount 行）不启用这条保护：只放了两部片子的
// 库被清空很可能是用户自己删的，拦下来反而像扫描失灵，且误删代价有限。
//
// 用户确实删空整个库时也走跳过路径：跳过收尾不等于删不掉，页面上的删除按钮
// 仍然是直接硬删除；这里只保证不因为一次读盘异常而把整库记录抹掉。
const vanishGuardMinBulkCount = 20

func shouldSkipVanishedPrune(totalRows int, seen map[string]struct{}) (bool, string) {
	if len(seen) > 0 || totalRows < vanishGuardMinBulkCount {
		return false, ""
	}
	return true, "scan walked no video files but the library still has rows; treating the root as offline"
}

// pruneVanishedRows 对全量扫描发现「本次没走到」的行做统一收尾。
//
// 判定口径与 watcher 的 RemovePath 一致：磁盘上已经不存在的 .strm 指针直接
// 硬删除（否则每轮扫描都只会把同一批幽灵行重新标成 missing），本地实体文件
// 仍只标记失联，等挂载/硬盘恢复。
//
// seen 是本轮实际走过的路径集合：命中即说明文件还在，省掉一次 stat；
// 传 nil（没有这层信息时）则退回逐个 stat 判定。
//
// 注意调用顺序：根路径不可达时 scanLibrary 会直接跳过该根、根本不进这里，
// 所以「整条挂载掉线」不会走到硬删除；能到这里只能说明根本身可读，只是这些
// 具体的 STRM 指针不在了。
func (s *ScannerService) pruneVanishedRows(ctx context.Context, rows []vanishedRow, seen map[string]struct{}) (int64, error) {
	if skip, reason := shouldSkipVanishedPrune(len(rows), seen); skip {
		if s.log != nil {
			s.log.Warn("skip vanished media prune", zap.String("reason", reason),
				zap.Int("candidates", len(rows)))
		}
		return 0, nil
	}
	seenAt := time.Now()
	stale := make([]string, 0, len(rows))
	hard := make([]string, 0, len(rows))
	present := make([]string, 0, len(rows))
	for _, row := range rows {
		if row.Path == "" {
			continue
		}
		// 本轮 walk 走过这条路径 -> 文件仍然存在。
		if _, ok := seen[filepath.Clean(row.Path)]; ok {
			present = append(present, row.ID)
			continue
		}
		// 没走过再 stat 复核一次：按根扫描时，见到的集合只覆盖当前根，
		// 不代表别的根下的媒体真的消失了。
		if _, err := os.Stat(row.Path); err == nil {
			continue
		} else if !os.IsNotExist(err) {
			// 权限/IO/挂载错误不能当作「文件已删除」的证据。
			continue
		}
		switch vanishedActionForPath(row.Path, true) {
		case vanishedHardDelete:
			hard = append(hard, row.ID)
		default:
			// 改名墓碑与本地实体文件都走「标记失联」：扫描侧不做软删除，
			// 旧路径的行留给 ingest 的别名迁移去接管，迁不走时也只是失联，
			// 不会像硬删那样丢掉已刮削的元数据。
			stale = append(stale, row.ID)
		}
	}
	// 走到过 = 这一轮确实看到过。未变化的文件在 ingest 里走快路径直接返回，
	// 根本进不了 upsert，所以 last_seen_at 只能在这里统一刷新。
	if err := s.touchLastSeenAt(ctx, present, seenAt); err != nil && s.log != nil {
		s.log.Warn("refresh media last_seen_at failed",
			zap.Int("candidates", len(present)), zap.Error(err))
	}
	removed, err := s.markMediaMissingByIDs(ctx, stale)
	if err != nil {
		return removed, err
	}
	if len(hard) > 0 {
		count, err := s.deleteMediaByIDs(ctx, hard, true)
		if err != nil {
			return removed, err
		}
		removed += count
		if s.log != nil {
			s.log.Info("pruned vanished media rows",
				zap.Int("strm_deleted", len(hard)),
				zap.Int("marked_missing", len(stale)))
		}
	}
	return removed, nil
}

// touchLastSeenAt 刷新本轮扫描确实走到过的媒体行的 last_seen_at。
//
// 为什么放在扫描收尾而不是 upsert：upsert 只处理「新建行」和「从失联恢复」
// 两种情况，未变化的文件在 ingest 里就走快路径返回了，一次健康重扫可以做到
// updated_at 全变、last_seen_at 一条不动。收尾阶段手里的 seen 集合是唯一
// 「这一轮到底看到过哪些文件」的事实来源，把它映射成行 ID 再统一落库最省事。
//
// 只写 last_seen_at 一列，且用 UpdateColumn：它不触发 GORM 的 updated_at
// 自动填充。updated_at 同时是缓存失效与「最近更新」排序的依据，被整轮扫描
// 改写会让首页顺序集体抖动一次，所以刻意不动它。
//
// 分批提交避免整库一把写锁；这一列不参与任何排序/筛选，因此不冲媒体缓存
// （否则每轮扫描都要把全站 media: 前缀清一遍）。
func (s *ScannerService) touchLastSeenAt(ctx context.Context, ids []string, seenAt time.Time) error {
	if len(ids) == 0 {
		return nil
	}
	const batch = 500
	for i := 0; i < len(ids); i += batch {
		end := i + batch
		if end > len(ids) {
			end = len(ids)
		}
		// 已经比本轮更晚的行（并发扫描、时钟回拨）不倒退。
		if err := s.repo.DB.WithContext(ctx).Model(&model.Media{}).
			Where("id IN ? AND (last_seen_at IS NULL OR last_seen_at < ?)", ids[i:end], seenAt).
			UpdateColumn("last_seen_at", seenAt).Error; err != nil {
			return err
		}
	}
	return nil
}

func (s *ScannerService) markMediaMissingByIDs(ctx context.Context, ids []string) (int64, error) {
	if len(ids) == 0 {
		return 0, nil
	}
	const batch = 500
	var changed int64
	now := time.Now()
	for i := 0; i < len(ids); i += batch {
		end := i + batch
		if end > len(ids) {
			end = len(ids)
		}
		result := s.repo.DB.WithContext(ctx).Model(&model.Media{}).
			Where("id IN ? AND (availability_state IS NULL OR availability_state <> ?)", ids[i:end], "missing").
			Updates(map[string]any{"availability_state": "missing", "missing_since": now})
		if result.Error != nil {
			return changed, result.Error
		}
		changed += result.RowsAffected
	}
	if changed > 0 {
		s.invalidateMediaCache(ctx)
	}
	return changed, nil
}

func pathBelongsToRoot(pathValue, rootPath string) bool {
	pathValue = filepath.Clean(strings.TrimSpace(pathValue))
	rootPath = filepath.Clean(strings.TrimSpace(rootPath))
	if pathValue == "" || rootPath == "" || pathValue == "." || rootPath == "." {
		return false
	}
	return strings.EqualFold(pathValue, rootPath) || pathWithin(pathValue, rootPath)
}

// deleteMediaByIDs removes media rows in fixed-size batches so each write
// transaction stays short and the global write gate is released frequently.
//
// hard=true 时顺带清掉指向这些行的附属数据（播放历史、收藏、播放列表项、
// 探测结果、片头片尾片段、刮削任务）。否则硬删除只清 media 表，海报墙干净了
// 却会留下一批引用不存在媒体的孤儿行——「继续观看」里点进去 404 就是这么来的。
func (s *ScannerService) deleteMediaByIDs(ctx context.Context, ids []string, hard bool) (int64, error) {
	const batch = 500
	var removed int64
	for i := 0; i < len(ids); i += batch {
		end := i + batch
		if end > len(ids) {
			end = len(ids)
		}
		q := s.repo.DB.WithContext(ctx)
		if hard {
			q = q.Unscoped()
		}
		res := q.Where("id IN ?", ids[i:end]).Delete(&model.Media{})
		if res.Error != nil {
			return removed, res.Error
		}
		removed += res.RowsAffected
		if hard {
			purgeMediaDependents(ctx, s.repo.DB, s.log, ids[i:end])
		}
	}
	if removed > 0 {
		s.invalidateMediaCache(ctx)
	}
	return removed, nil
}

// isSTRMMediaPath 判断一行媒体是否由 .strm 指针文件代表。
//
// 只认扩展名，不看内容：STRM 行的本质是「指向网盘的链接」，链接文件消失
// 就意味着媒体本身已经不在库里；而 .mkv/.mp4 这类本地实体文件消失，仍可能
// 是挂载没挂上或硬盘临时离线，必须保留记录等它回来。
func isSTRMMediaPath(path string) bool {
	return strings.EqualFold(filepath.Ext(strings.TrimSpace(path)), ".strm")
}

func (s *ScannerService) pruneMissingCloudMedia(ctx context.Context, libraryID string, seen map[string]struct{}) (int64, error) {
	return s.pruneMissingCloudMediaForLibraries(ctx, []string{libraryID}, seen)
}

func (s *ScannerService) pruneMissingCloudMediaForRoot(ctx context.Context, libraryID, rootID string, seen map[string]struct{}) (int64, error) {
	if strings.TrimSpace(libraryID) == "" || strings.TrimSpace(rootID) == "" {
		return 0, nil
	}
	var rows []struct {
		ID   string
		Path string
	}
	if err := s.repo.DB.WithContext(ctx).
		Model(&model.Media{}).
		Select("id, path").
		Where("library_id = ? AND library_root_id = ? AND path LIKE ?", libraryID, rootID, "cloud://%").
		Find(&rows).Error; err != nil {
		return 0, err
	}
	stale := make([]string, 0)
	for _, row := range rows {
		if _, ok := seen[row.Path]; ok {
			continue
		}
		stale = append(stale, row.ID)
	}
	return s.deleteMediaByIDs(ctx, stale, true)
}

func (s *ScannerService) pruneMissingCloudMediaForLibraries(ctx context.Context, libraryIDs []string, seen map[string]struct{}) (int64, error) {
	if len(libraryIDs) == 0 {
		return 0, nil
	}
	var rows []struct {
		ID   string
		Path string
	}
	if err := s.repo.DB.WithContext(ctx).
		Model(&model.Media{}).
		Select("id, path").
		Where("library_id IN ? AND path LIKE ?", libraryIDs, "cloud://%").
		Find(&rows).Error; err != nil {
		return 0, err
	}
	stale := make([]string, 0)
	for _, row := range rows {
		if _, ok := seen[row.Path]; ok {
			continue
		}
		stale = append(stale, row.ID)
	}
	return s.deleteMediaByIDs(ctx, stale, true)
}

func (s *ScannerService) autoScrapeEnabled(ctx context.Context) bool {
	if s.repo == nil || s.repo.Setting == nil {
		return false
	}
	value, err := s.repo.Setting.Get(ctx, "scrape.auto_on_scan")
	if err != nil {
		s.log.Warn("read scrape.auto_on_scan failed", zap.Error(err))
		return false
	}
	switch strings.ToLower(strings.TrimSpace(value)) {
	case "1", "true", "yes", "on", "enabled":
		return true
	default:
		return false
	}
}
