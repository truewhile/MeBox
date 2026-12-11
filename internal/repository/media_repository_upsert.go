package repository

import (
	"context"
	"errors"
	"path/filepath"
	"strings"
	"time"

	"gorm.io/gorm"
	"gorm.io/gorm/clause"

	"github.com/truewhile/MeBox/internal/model"
)

// MediaUpsertItem carries a media row and optional sibling paths from an
// earlier keep_ext naming mode. An alias is only used when the exact new path
// does not exist in the database; in that case the existing row is migrated to
// the new path so scraped metadata survives renames such as:
//
//	foo.strm -> foo.mkv.strm
//	foo.mkv.strm -> foo.strm
type MediaUpsertItem struct {
	Media      *model.Media
	AliasPaths []string
}

// Upsert inserts or updates a media row keyed by Path (unique index).
//
// 重要：当一条行已经存在时，scanner 重扫只应该刷新文件级元数据
// （时长、宽高、编码、容器、大小），不能把刮削器维护的字段（标题改写、
// 海报、TMDb/Bangumi ID、scrape_status 等）覆盖回零值。
//
// 之前用 Assign(*m).FirstOrCreate(m) 会把整张零值结构体写回，导致：
//  1. scrape_status 从 'matched' / 'no_match' 被清空成 ”；
//  2. 新建行使 GORM `default:pending` 也得不到应用（因为 zero value 被
//     显式写入）。这两个问题都让 EnrichLibrary(WHERE scrape_status='pending')
//     永远捞不到数据。
func (r *MediaRepository) Upsert(ctx context.Context, m *model.Media) error {
	return r.UpsertWithAliases(ctx, m, nil)
}

// UpsertWithAliases is Upsert with explicit, filesystem-verified STRM sibling
// aliases. It preserves the old row's ID, CreatedAt and scraped metadata while
// moving it to the current path.
func (r *MediaRepository) UpsertWithAliases(ctx context.Context, m *model.Media, aliasPaths []string) error {
	return r.UpsertBatchWithAliases(ctx, []MediaUpsertItem{{Media: m, AliasPaths: aliasPaths}})
}

// UpsertBatch 在单个事务里逐条执行 Upsert：扫描一批只提交（fsync）一次，
// 而不是每条一个隐式事务。任一条目落库失败不影响批内已成功的条目——
// 事务回滚后由调用方退回逐条 Upsert 兜底。
//
// OpenSearch 索引同步（HTTP，4s 超时）必须在事务提交之后统一执行：放在
// 事务内会把 SQLite 写锁挂起在网络 IO 上，且批内用非事务连接回读只能
// 拿到提交前的旧版本数据，把陈旧内容写进索引。
func (r *MediaRepository) UpsertBatch(ctx context.Context, items []*model.Media) error {
	mapped := make([]MediaUpsertItem, 0, len(items))
	for _, item := range items {
		if item != nil {
			mapped = append(mapped, MediaUpsertItem{Media: item})
		}
	}
	return r.UpsertBatchWithAliases(ctx, mapped)
}

// UpsertBatchWithAliases runs alias-aware upserts in one transaction.
func (r *MediaRepository) UpsertBatchWithAliases(ctx context.Context, items []MediaUpsertItem) error {
	if len(items) == 0 {
		return nil
	}
	indexIDs := make([]string, 0, len(items))
	err := withSQLiteBusyRetry(ctx, func() error {
		indexIDs = indexIDs[:0]
		return r.db.WithContext(ctx).Transaction(func(tx *gorm.DB) error {
			for _, item := range items {
				if item.Media == nil {
					continue
				}
				id, err := r.upsertWithDB(ctx, tx, item.Media, item.AliasPaths)
				if err != nil {
					return err
				}
				if id != "" {
					indexIDs = append(indexIDs, id)
				}
			}
			return nil
		})
	})
	if err != nil {
		return err
	}
	r.indexByIDBestEffort(ctx, indexIDs)
	return nil
}

// indexByIDBestEffort 在事务提交后按 ID 回读最新行并同步搜索索引。
func (r *MediaRepository) indexByIDBestEffort(ctx context.Context, ids []string) {
	backend, ok := r.searchBackend.(MediaSearchSyncBackend)
	if !ok {
		return
	}
	unique := make([]string, 0, len(ids))
	seen := make(map[string]struct{}, len(ids))
	for _, id := range ids {
		if id == "" {
			continue
		}
		if _, exists := seen[id]; !exists {
			seen[id] = struct{}{}
			unique = append(unique, id)
		}
	}
	// Read committed rows and submit one bulk per bounded batch. Keep network
	// work outside the transaction and below SQLite's parameter limit.
	const batchSize = 500
	for start := 0; start < len(unique); start += batchSize {
		batch := unique[start:min(start+batchSize, len(unique))]
		rows, err := r.ListMediaByIDs(ctx, batch)
		if err == nil {
			err = backend.IndexMedia(ctx, rows)
		}
		if err != nil {
			// The primary write has committed; do not report a failed upsert and
			// make scanners repeat it. Surface the separate index failure instead.
			r.db.Logger.Error(ctx, "media saved but search index sync failed for %d items: %v", len(batch), err)
		}
	}
}

// upsertWithDB 落库（新建、更新或从旧路径迁移），返回需要重建索引的媒体 ID。
func (r *MediaRepository) upsertWithDB(ctx context.Context, db *gorm.DB, m *model.Media, aliasPaths []string) (string, error) {
	existing, created, adopted, err := r.findOrCreateMediaByPath(ctx, db, m, aliasPaths)
	if err != nil {
		return "", err
	}
	if created {
		return m.ID, nil
	}

	// 孤儿行回收：原库已被删除时（DeleteLibrary 硬删库行；扫描与删除并发时扫描也会
	// 把行写回已删库），这条行会钉死在不存在的 library_id 上。media.path 是全局唯一
	// 索引，重扫既插不进同路径新行，又因 LibraryID 非空而拒绝迁移归属，于是新库/重建库
	// 永远查不到这些条目（表现为"扫描明明有文件，库却是空的"）。这里显式识别并允许迁移。
	reclaimLibrary := r.mediaRowLibraryIsOrphaned(ctx, db, existing.LibraryID, m.LibraryID, m.Path)
	updates := mediaUpsertUpdates(existing, *m, reclaimLibrary)
	if adopted {
		updates["path"] = m.Path
		if existing.DeletedAt.Valid {
			updates["deleted_at"] = nil
		}
	}
	if len(updates) == 0 {
		*m = existing
		return "", nil
	}
	if err := db.WithContext(ctx).Unscoped().Model(&model.Media{}).
		Where("id = ?", existing.ID).Updates(updates).Error; err != nil {
		return "", err
	}
	// 回写 ID / 不可变字段，让 caller 拿到完整的现有行。
	if adopted {
		existing.Path = m.Path
		existing.DeletedAt = gorm.DeletedAt{}
	}
	if _, ok := updates["availability_state"]; ok {
		existing.AvailabilityState = "available"
		existing.MissingSince = nil
		now := updates["last_seen_at"].(time.Time)
		existing.LastSeenAt = &now
	}
	*m = existing
	return existing.ID, nil
}

// mediaRowLibraryIsOrphaned reports whether a media row is still pinned to a
// library that no longer exists.
//
// 删除媒体库会硬删库行（见 MediaService.DeleteLibrary），但扫描与删除并发时，
// 已在途的扫描仍可能把这批文件写回已删库的 library_id；历史数据里也可能留下
// 指向早已消失的库的行。因为 media.path 是全局唯一索引，这些行一旦存在：
//  1. 重扫无法插入同路径的新行（唯一约束冲突）；
//  2. addMediaPlacementUpdates 又因为 existing.LibraryID 非空而拒绝迁移归属。
//
// 结果就是新库 / 重建的同名库永远查不到这些条目，扫描报告有文件而库显示为空。
// 这里把"原库已不存在"这种情况单独判定出来，交给扫描把归属迁移到当前库。
func (r *MediaRepository) mediaRowLibraryIsOrphaned(ctx context.Context, db *gorm.DB, existingLibraryID, incomingLibraryID, incomingPath string) bool {
	existingLibraryID = strings.TrimSpace(existingLibraryID)
	incomingLibraryID = strings.TrimSpace(incomingLibraryID)
	// 归属未变或原行为空（后者走既有的回填分支）时无需查库。
	if existingLibraryID == "" || existingLibraryID == incomingLibraryID {
		return false
	}
	// 云盘媒体的归属迁移由 addMediaPlacementUpdates 无条件处理，无需再查库。
	if strings.HasPrefix(strings.ToLower(strings.TrimSpace(incomingPath)), "cloud://") {
		return false
	}
	if db == nil || !db.Migrator().HasTable(&model.Library{}) {
		return false
	}
	var count int64
	// 刻意不加 Unscoped：软删除的库同样不再出现在库里，挂在它下面的媒体行
	// 也属于"查不到"的孤儿，一并允许回收。查询失败时保守处理：宁可保留旧
	// 归属，也不要把仍有效的库误判成孤儿。
	if err := db.WithContext(ctx).Model(&model.Library{}).
		Where("id = ?", existingLibraryID).Count(&count).Error; err != nil {
		return false
	}
	return count == 0
}

func (r *MediaRepository) findOrCreateMediaByPath(ctx context.Context, db *gorm.DB, m *model.Media, aliasPaths []string) (model.Media, bool, bool, error) {
	var existing model.Media
	err := db.WithContext(ctx).Unscoped().Where("path = ?", m.Path).First(&existing).Error
	if errors.Is(err, gorm.ErrRecordNotFound) {
		if alias, aliasErr := r.findMediaByAlias(ctx, db, m.Path, aliasPaths); aliasErr == nil {
			return alias, false, true, nil
		} else if !errors.Is(aliasErr, gorm.ErrRecordNotFound) {
			return model.Media{}, false, false, aliasErr
		}
		// 新行：保证 scrape_status 走 GORM default:pending（即留空让数据库填）。
		if m.ScrapeStatus == "" {
			m.ScrapeStatus = "pending"
		}
		now := time.Now()
		m.AvailabilityState = "available"
		m.MissingSince = nil
		m.LastSeenAt = &now
		// PostgreSQL 唯一键异常会中止整个事务，之后重查也会失败。
		// DO NOTHING 保持事务可用，并兼容 path 的表达式唯一索引。
		result := db.WithContext(ctx).Clauses(clause.OnConflict{DoNothing: true}).Create(m)
		if result.Error != nil {
			return model.Media{}, false, false, result.Error
		}
		if result.RowsAffected > 0 {
			return *m, true, false, nil
		}
		if err := db.WithContext(ctx).Unscoped().Where("path = ?", m.Path).First(&existing).Error; err != nil {
			return model.Media{}, false, false, err
		}
		return existing, false, false, nil
	}
	if err != nil {
		return model.Media{}, false, false, err
	}
	return existing, false, false, nil
}

func (r *MediaRepository) findMediaByAlias(ctx context.Context, db *gorm.DB, currentPath string, aliasPaths []string) (model.Media, error) {
	aliases := make([]string, 0, len(aliasPaths))
	seen := make(map[string]struct{}, len(aliasPaths))
	for _, alias := range aliasPaths {
		alias = filepath.Clean(strings.TrimSpace(alias))
		if alias == "" || alias == "." || alias == filepath.Clean(currentPath) {
			continue
		}
		if _, ok := seen[alias]; ok {
			continue
		}
		seen[alias] = struct{}{}
		aliases = append(aliases, alias)
	}
	if len(aliases) == 0 {
		return model.Media{}, gorm.ErrRecordNotFound
	}
	var existing model.Media
	err := db.WithContext(ctx).Unscoped().
		Where("path IN ?", aliases).
		Order("CASE WHEN scrape_status = 'matched' THEN 0 ELSE 1 END ASC, " +
			"CASE WHEN COALESCE(poster_url, '') <> '' OR COALESCE(overview, '') <> '' THEN 0 ELSE 1 END ASC, " +
			"CASE WHEN deleted_at IS NULL THEN 0 ELSE 1 END ASC, updated_at DESC, created_at DESC").
		First(&existing).Error
	return existing, err
}

func mediaUpsertUpdates(existing, incoming model.Media, reclaimLibrary bool) map[string]any {
	updates := map[string]any{}
	if existing.AvailabilityState != "available" || existing.MissingSince != nil {
		updates["availability_state"] = "available"
		updates["missing_since"] = nil
		updates["last_seen_at"] = time.Now()
	}
	addMediaFileScanUpdates(updates, existing, incoming)
	addMediaTitleUpdates(updates, existing, incoming)
	addMediaExternalIDUpdates(updates, existing, incoming)
	addMatchedMediaMetadataUpdates(updates, existing, incoming)
	addMediaArtworkUpdates(updates, existing, incoming)
	addMediaPlacementUpdates(updates, existing, incoming, reclaimLibrary)
	addMediaSTRMUpdate(updates, existing, incoming)
	addMediaPartUpdates(updates, existing, incoming)
	return updates
}

// addMediaPartUpdates 刷新多段归组字段。
//
// 刻意不写 is_primary：主段由扫描收尾的归组（reconcileMediaParts）统一判定，
// 单条 upsert 时还不知道同一组里最小序号是多少。这里只落 PartGroup /
// PartIndex，避免「扫描中途把主段和分段都写成主段」这种抖动。
func addMediaPartUpdates(updates map[string]any, existing, incoming model.Media) {
	setIfChanged(updates, "part_group", existing.PartGroup, incoming.PartGroup)
	if incoming.PartIndex > 0 {
		setIfChanged(updates, "part_index", existing.PartIndex, incoming.PartIndex)
	}
}

func addMediaFileScanUpdates(updates map[string]any, existing, incoming model.Media) {
	// 已存在：仅刷新文件层面的字段。
	setIfChanged(updates, "size_bytes", existing.SizeBytes, incoming.SizeBytes)
	setIfChanged(updates, "duration_sec", existing.DurationSec, incoming.DurationSec)
	setIfChanged(updates, "width", existing.Width, incoming.Width)
	setIfChanged(updates, "height", existing.Height, incoming.Height)
	setIfChanged(updates, "video_codec", existing.VideoCodec, incoming.VideoCodec)
	setIfChanged(updates, "audio_codec", existing.AudioCodec, incoming.AudioCodec)
	setIfChanged(updates, "container", existing.Container, incoming.Container)
	if existing.DeletedAt.Valid {
		updates["deleted_at"] = nil
	}
	// 回填硬链接身份标识，便于后续扫描去重（避免重复识别/多倍占用）。
	if incoming.FileID != "" && incoming.FileID != existing.FileID {
		updates["file_id"] = incoming.FileID
	}
}

func addMediaTitleUpdates(updates map[string]any, existing, incoming model.Media) {
	if incoming.Title != "" {
		// scanner 给出的标题只是从路径推导，刮削后 title 已被替换为
		// 真实剧名。仅在 existing 还停留在 'pending'/'' 时回填扫描标题，
		// 避免覆盖刮削结果。
		if incoming.ScrapeStatus == "matched" || existing.ScrapeStatus == "pending" || existing.ScrapeStatus == "" || existing.ScrapeStatus == "no_match" {
			titleChanged := !strings.EqualFold(strings.TrimSpace(existing.Title), strings.TrimSpace(incoming.Title))
			yearChanged := incoming.Year > 0 && existing.Year != incoming.Year
			setIfChanged(updates, "title", existing.Title, incoming.Title)
			if incoming.Year > 0 {
				setIfChanged(updates, "year", existing.Year, incoming.Year)
			}
			if incoming.ReleaseDate != "" {
				setIfChanged(updates, "release_date", existing.ReleaseDate, incoming.ReleaseDate)
			}
			if strings.TrimSpace(existing.ScrapeStatus) == "no_match" && incoming.ScrapeStatus != "matched" && (titleChanged || yearChanged) {
				updates["scrape_status"] = "pending"
			}
		}
	}
}

func addMediaExternalIDUpdates(updates map[string]any, existing, incoming model.Media) {
	status := strings.TrimSpace(existing.ScrapeStatus)
	if !mediaCanRefreshExternalIDs(status, incoming) {
		return
	}
	changedExternalID := addIncomingMediaProviderIDs(updates, existing, incoming)
	if incoming.Year > 0 && existing.Year <= 0 {
		updates["year"] = incoming.Year
	}
	if incoming.ReleaseDate != "" && existing.ReleaseDate == "" {
		updates["release_date"] = incoming.ReleaseDate
	}
	if changedExternalID && (status == "no_match" || status == "matched") && incoming.ScrapeStatus != "matched" {
		updates["scrape_status"] = "pending"
	}
}

func mediaCanRefreshExternalIDs(existingStatus string, incoming model.Media) bool {
	return existingStatus == "pending" || existingStatus == "" || existingStatus == "no_match" ||
		incoming.ScrapeStatus == "matched" || strings.HasPrefix(strings.ToLower(strings.TrimSpace(incoming.Path)), "cloud://")
}

func addMatchedMediaMetadataUpdates(updates map[string]any, existing, incoming model.Media) {
	if incoming.ScrapeStatus == "matched" {
		setIfChanged(updates, "scrape_status", existing.ScrapeStatus, incoming.ScrapeStatus)
		addMatchedMediaDetailUpdates(updates, existing, incoming)
		addIncomingMediaProviderIDs(updates, existing, incoming)
	}
}

func addMatchedMediaDetailUpdates(updates map[string]any, existing, incoming model.Media) {
	setNonEmptyMediaString(updates, "original_name", existing.OriginalName, incoming.OriginalName)
	setNonEmptyMediaString(updates, "episode_title", existing.EpisodeTitle, incoming.EpisodeTitle)
	setNonEmptyMediaString(updates, "poster_url", existing.PosterURL, incoming.PosterURL)
	setNonEmptyMediaString(updates, "backdrop_url", existing.BackdropURL, incoming.BackdropURL)
	setNonEmptyMediaString(updates, "overview", existing.Overview, incoming.Overview)
	setNonEmptyMediaString(updates, "languages", existing.Languages, incoming.Languages)
	setNonEmptyMediaString(updates, "countries", existing.Countries, incoming.Countries)
	setNonEmptyMediaString(updates, "genres", existing.Genres, incoming.Genres)
	if incoming.Rating > 0 {
		setIfChanged(updates, "rating", existing.Rating, incoming.Rating)
	}
	if incoming.Year > 0 {
		setIfChanged(updates, "year", existing.Year, incoming.Year)
	}
	if incoming.ReleaseDate != "" {
		setIfChanged(updates, "release_date", existing.ReleaseDate, incoming.ReleaseDate)
	}
	if incoming.NSFW && !existing.NSFW {
		updates["nsfw"] = true
	}
}

func addMediaArtworkUpdates(updates map[string]any, existing, incoming model.Media) {
	if incoming.PosterURL != "" {
		setIfChanged(updates, "poster_url", existing.PosterURL, incoming.PosterURL)
	}
	if incoming.BackdropURL != "" {
		setIfChanged(updates, "backdrop_url", existing.BackdropURL, incoming.BackdropURL)
	}
}

func addMediaPlacementUpdates(updates map[string]any, existing, incoming model.Media, reclaimLibrary bool) {
	// 云盘媒体：同一 cloud:// 文件可能先被父目录库扫描入库，之后用户按二级
	// 分类重新挂载/扫描到更精确的分类库。此时让 library_id 迁移到当前扫描库，
	// 否则媒体被钉死在旧库、新分类库里看不到(表现为"媒体部分消失")。
	// 本地媒体物理位置固定：仅在原 library_id 为空、或原库已不存在（孤儿行，
	// reclaimLibrary）时才回填/迁移，既避免把仍属于其他库的本地媒体抢走，
	// 又能让扫描回收被删除库遗留的行。
	if isCloudMediaPath := strings.HasPrefix(strings.ToLower(strings.TrimSpace(incoming.Path)), "cloud://"); incoming.LibraryID != "" && incoming.LibraryID != existing.LibraryID {
		if isCloudMediaPath || existing.LibraryID == "" || reclaimLibrary {
			updates["library_id"] = incoming.LibraryID
		}
	}
	if incoming.LibraryRootID != "" && incoming.LibraryRootID != existing.LibraryRootID {
		updates["library_root_id"] = incoming.LibraryRootID
	}
	if incoming.RelativePath != "" && incoming.RelativePath != existing.RelativePath {
		updates["relative_path"] = incoming.RelativePath
	}
	seasonChanged := (incoming.SeasonNum > 0 || incoming.EpisodeNum > 0) && existing.SeasonNum != incoming.SeasonNum
	episodeChanged := incoming.EpisodeNum > 0 && existing.EpisodeNum != incoming.EpisodeNum
	if seasonChanged {
		updates["season_num"] = incoming.SeasonNum
	}
	if episodeChanged {
		updates["episode_num"] = incoming.EpisodeNum
	}
	// 半集的小数部分独立于整数集号比较：S01E11.5 重命名/新增/删除时都要落库，
	// 否则「11」与「11.5」会被当成同一集折叠。
	if existing.EpisodeFraction != incoming.EpisodeFraction {
		updates["episode_fraction"] = incoming.EpisodeFraction
	}
	if strings.TrimSpace(existing.ScrapeStatus) == "no_match" && incoming.ScrapeStatus != "matched" && (seasonChanged || episodeChanged) {
		updates["scrape_status"] = "pending"
	}
}

func addMediaSTRMUpdate(updates map[string]any, existing, incoming model.Media) {
	if incoming.STRMURL != "" {
		setIfChanged(updates, "strm_url", existing.STRMURL, incoming.STRMURL)
	}
}

func addIncomingMediaProviderIDs(updates map[string]any, existing, incoming model.Media) bool {
	changed := false
	if incoming.TMDbID > 0 && existing.TMDbID != incoming.TMDbID {
		updates["tm_db_id"] = incoming.TMDbID
		changed = true
	}
	if incoming.BangumiID > 0 && existing.BangumiID != incoming.BangumiID {
		updates["bangumi_id"] = incoming.BangumiID
		changed = true
	}
	if incoming.DoubanID != "" && strings.TrimSpace(existing.DoubanID) != strings.TrimSpace(incoming.DoubanID) {
		updates["douban_id"] = incoming.DoubanID
		changed = true
	}
	if incoming.TheTVDBID != "" && strings.TrimSpace(existing.TheTVDBID) != strings.TrimSpace(incoming.TheTVDBID) {
		updates["thetvdb_id"] = incoming.TheTVDBID
		changed = true
	}
	return changed
}

func setNonEmptyMediaString(updates map[string]any, key, current, next string) {
	if next != "" {
		setIfChanged(updates, key, current, next)
	}
}

func setIfChanged[T comparable](updates map[string]any, key string, current, next T) {
	if current != next {
		updates[key] = next
	}
}
