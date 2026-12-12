package service

import (
	"context"
	"os"
	"path/filepath"
	"strings"

	"go.uber.org/zap"

	"github.com/truewhile/MeBox/internal/model"
)

// ingestFile upserts a single media file. seenInodes dedups hardlinks within a
// single scan; pass a fresh map for one-off ingests. It mutates res counters.
func (s *ScannerService) ingestFile(ctx context.Context, lib *model.Library, root *model.LibraryRoot, path string, size int64, seenInodes map[string]string, existingMedia map[string]existingLocalMedia, writeBatch *localMediaWriteBatch, res *ScanResult) {
	res.Visited++
	ext := strings.ToLower(filepath.Ext(path))
	cleanPath := filepath.Clean(path)

	fileID, skippedDuplicate := s.recordLocalFileIdentity(ctx, path, seenInodes, existingMedia, res)
	if skippedDuplicate {
		return
	}

	parsedSeason, parsedEpisode, parsedFraction := ParseEpisodeParts(path)
	localMeta := s.readLocalScanMetadata(lib, root, path, parsedSeason, parsedEpisode)
	media := s.buildLocalScanMedia(localScanMediaInput{
		lib:            lib,
		root:           root,
		path:           path,
		ext:            ext,
		fileID:         fileID,
		size:           size,
		parsedSeason:   parsedSeason,
		parsedEpisode:  parsedEpisode,
		parsedFraction: parsedFraction,
		localMeta:      localMeta,
	})
	isNewMedia, skipUnchanged := s.localMediaScanState(localMediaScanStateInput{
		ctx:           ctx,
		path:          path,
		cleanPath:     cleanPath,
		ext:           ext,
		size:          size,
		localMeta:     localMeta,
		incoming:      media,
		existingMedia: existingMedia,
	})
	if skipUnchanged {
		res.Skipped++
		return
	}
	if localMeta != nil {
		res.LocalMetadata++
	}

	s.writeLocalScanMedia(localScanWriteInput{
		ctx:        ctx,
		path:       path,
		media:      media,
		isNewMedia: isNewMedia,
		writeBatch: writeBatch,
		after:      s.localIngestAfter(ctx, media, ext, localMeta),
		res:        res,
	})
}

func (s *ScannerService) recordLocalFileIdentity(ctx context.Context, path string, seenInodes map[string]string, existingMedia map[string]existingLocalMedia, res *ScanResult) (string, bool) {
	fileID, hasID := fileIdentity(path)
	if !hasID {
		return "", false
	}
	if first, ok := seenInodes[fileID]; ok && first != path {
		res.Skipped++
		s.log.Debug("scan skip hardlink duplicate",
			zap.String("path", path), zap.String("primary", first))
		return fileID, true
	}
	if existingMedia == nil {
		if other, ok := s.duplicateByFileID(ctx, fileID, path); ok {
			res.Skipped++
			s.log.Debug("scan skip hardlink duplicate (existing)",
				zap.String("path", path), zap.String("primary", other))
			return fileID, true
		}
	}
	seenInodes[fileID] = path
	return fileID, false
}

func (s *ScannerService) readLocalScanMetadata(lib *model.Library, root *model.LibraryRoot, path string, parsedSeason, parsedEpisode int) *LocalMetadata {
	rootPath := lib.Path
	if root != nil && strings.TrimSpace(root.Path) != "" {
		rootPath = root.Path
	}
	seriesLike := librarySupportsSeasons(lib) || parsedSeason > 0 || parsedEpisode > 0
	if mediaLooksLikeTheatricalFeature(&model.Media{Path: path}) {
		seriesLike = false
	}
	localMeta, err := ReadLocalMetadata(path, rootPath, seriesLike)
	if err != nil {
		s.log.Warn("read local metadata failed", zap.String("path", path), zap.Error(err))
	}
	return localMeta
}

type localMediaScanStateInput struct {
	ctx           context.Context
	path          string
	cleanPath     string
	ext           string
	size          int64
	localMeta     *LocalMetadata
	incoming      *model.Media
	existingMedia map[string]existingLocalMedia
}

func (s *ScannerService) localMediaScanState(in localMediaScanStateInput) (bool, bool) {
	if in.existingMedia == nil {
		return !s.mediaPathExists(in.ctx, in.path), false
	}
	existing, exists := in.existingMedia[in.cleanPath]
	isNewMedia := !exists
	if exists && existing.AvailabilityState != "missing" && existing.MissingSince == nil && in.ext != ".strm" && existing.SizeBytes == in.size && !localMetadataNeedsRefresh(existing, in.localMeta) && !localDerivedMetadataNeedsRefresh(existing, in.incoming) {
		// Unchanged rows are skipped, but a row that never received ffprobe data
		// still needs a backfill probe so installing ffmpeg later repairs the library.
		s.queueProbeBackfillIfNeeded(in.path, in.ext, existing)
		return isNewMedia, true
	}
	return isNewMedia, false
}

// queueProbeBackfillIfNeeded re-queues ffprobe for an unchanged media row that
// still carries no technical metadata, reporting whether a probe was queued.
//
// The incremental skip above only compares file size and metadata, so a library
// scanned while ffprobe was unavailable kept duration/resolution/codec empty
// forever: installing ffmpeg and rescanning did nothing, and the only way out was
// a per-item manual "探测媒体轨". Only the probe is re-queued here — the row
// itself is not rewritten, so scraped metadata and titles stay untouched.
func (s *ScannerService) queueProbeBackfillIfNeeded(path, ext string, existing existingLocalMedia) bool {
	if !mediaExtensionSupportsProbe(ext) || !localMediaProbeDataMissing(existing) {
		return false
	}
	// Without a resolvable ffprobe/ffmpeg every queued probe would just fail, so
	// only queue when probing is actually possible right now.
	if s == nil || s.probe == nil || !s.probe.Available() {
		return false
	}
	if !s.queueLocalMediaProbe(path) {
		return false
	}
	if s.log != nil {
		s.log.Debug("rescan queued ffprobe backfill for media without track metadata", zap.String("path", path))
	}
	return true
}

// localMediaProbeDataMissing reports whether a media row has none of the fields
// ffprobe fills in. Requiring every field to be empty keeps genuinely probed
// media (which always yields at least a codec or a duration) out of the backfill
// path.
func localMediaProbeDataMissing(existing existingLocalMedia) bool {
	return existing.DurationSec <= 0 &&
		existing.Width <= 0 &&
		existing.Height <= 0 &&
		strings.TrimSpace(existing.VideoCodec) == "" &&
		strings.TrimSpace(existing.AudioCodec) == ""
}

type localScanMediaInput struct {
	lib            *model.Library
	root           *model.LibraryRoot
	path           string
	ext            string
	fileID         string
	size           int64
	parsedSeason   int
	parsedEpisode  int
	parsedFraction float64
	localMeta      *LocalMetadata
}

func (s *ScannerService) buildLocalScanMedia(in localScanMediaInput) *model.Media {
	title, year := CleanQueryWithRecognition(context.Background(), s.repo, in.path)
	if title == "" {
		title = mediaSidecarBase(in.path)
		if title == "" {
			title = strings.TrimSuffix(filepath.Base(in.path), in.ext)
		}
	}
	title, year = preferISOParentScrapeIdentity(in.path, in.lib.Path, title, year)

	media := &model.Media{
		LibraryID:       in.lib.ID,
		LibraryRootID:   libraryRootID(in.root),
		RelativePath:    localRelativePath(in.path, in.root),
		Title:           title,
		Year:            year,
		Path:            in.path,
		SizeBytes:       in.size,
		Container:       strings.TrimPrefix(in.ext, "."),
		FileID:          in.fileID,
		SeasonNum:       in.parsedSeason,
		EpisodeNum:      in.parsedEpisode,
		EpisodeFraction: in.parsedFraction,
	}
	if in.ext == ".strm" {
		media.Container = "strm"
		if targetURL, err := readLocalSTRMTarget(in.path); err == nil && targetURL != "" {
			media.STRMURL = targetURL
		} else if err != nil {
			s.log.Debug("read local strm failed", zap.String("path", in.path), zap.Error(err))
		}
	}
	if in.localMeta != nil {
		applyLocalMetadata(media, in.localMeta)
	}
	// 多段归组字段：入库时先按文件名算组键与段号（IsPrimary 一律 true，
	// 扫描收尾再按组内最小段号收敛），这样列表不会在扫描过程中抖动。
	applyMediaPartIdentity(media, in.lib, in.root, in.path)
	return media
}

func (s *ScannerService) localProbeAfter(path, ext string) func() {
	if !mediaExtensionSupportsProbe(ext) || s.probe == nil {
		return nil
	}
	return func() {
		s.queueLocalMediaProbe(path)
	}
}

// localIngestAfter 汇总「媒体行落库成功后」的附加动作：原有的 ffprobe 排队，
// 外加把 NFO 的 <actor> 异步灌进 persons / media_people。
//
// 挂在 after 回调里而不是 ingestFile 末尾：批量写入路径要等 Flush 才真正落库，
// after 是唯一能保证「行已经写进去、且每条只触发一次」的挂点。media 指针在
// 闭包里延后读取——批量新建路径上落库那一刻 ID 才回填；即便它仍为空，
// scheduleLocalPeopleSync 也会退回按 path 查 id。
func (s *ScannerService) localIngestAfter(ctx context.Context, media *model.Media, ext string, localMeta *LocalMetadata) func() {
	probe := s.localProbeAfter(media.Path, ext)
	if s.scraper == nil || localMeta == nil || len(localMeta.Actors) == 0 {
		return probe
	}
	actors := localMeta.Actors
	return func() {
		if probe != nil {
			probe()
		}
		s.scraper.scheduleLocalPeopleSync(ctx, media.ID, media.Path, actors)
	}
}

type localScanWriteInput struct {
	ctx        context.Context
	path       string
	media      *model.Media
	isNewMedia bool
	writeBatch *localMediaWriteBatch
	after      func()
	res        *ScanResult
}

func (s *ScannerService) writeLocalScanMedia(in localScanWriteInput) {
	if in.isNewMedia && in.writeBatch != nil {
		in.writeBatch.AddWithAfter(in.path, in.media, in.after)
		return
	}
	if err := s.repo.Media.UpsertWithAliases(in.ctx, in.media, missingSTRMPathAliases(in.path)); err != nil {
		addScanError(in.res, in.path, err)
		s.log.Warn("upsert media failed", zap.String("path", in.path), zap.Error(err))
		return
	}
	if in.after != nil {
		in.after()
	}
	if in.isNewMedia {
		in.res.Added++
	} else {
		in.res.Updated++
	}
	s.publishLocalScanProgress(in.path, in.res)
}

func (s *ScannerService) publishLocalScanProgress(path string, res *ScanResult) {
	s.hub.Publish("scan", map[string]any{
		"library_id": res.LibraryID,
		"path":       path,
		"visited":    res.Visited,
		"added":      res.Added,
		"updated":    res.Updated,
		"probed":     res.Probed,
		"local_meta": res.LocalMetadata,
	})
}

// duplicateByFileID reports an existing media path that shares the given inode
// identity but lives at a different path and still exists on disk.
func (s *ScannerService) duplicateByFileID(ctx context.Context, fileID, path string) (string, bool) {
	if fileID == "" {
		return "", false
	}
	var rows []model.Media
	if err := s.repo.DB.WithContext(ctx).
		Where("file_id = ? AND path <> ?", fileID, path).
		Limit(8).Find(&rows).Error; err != nil {
		return "", false
	}
	for _, r := range rows {
		if r.Path == "" {
			continue
		}
		if _, err := os.Stat(r.Path); err == nil {
			return r.Path, true
		}
	}
	return "", false
}

func (s *ScannerService) mediaPathExists(ctx context.Context, path string) bool {
	paths := []string{path}
	paths = append(paths, missingSTRMPathAliases(path)...)
	var count int64
	err := s.repo.DB.WithContext(ctx).Unscoped().Model(&model.Media{}).
		Where("path IN ?", paths).Count(&count).Error
	return err == nil && count > 0
}
