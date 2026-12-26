// 本文件负责「什么时候采人员」：PersonSyncService 只做采集与落库，
// 触发点集中在四条写库路径上——
//
//	刮削写库成功   → 后台采集一次并补简介（cast 会变，重抓要刷新）
//	NFO 入库成功   → 后台把 <actor> 灌进 persons / media_people（中文角色名来源）
//	整理/重识别    → 只在 media_people 为空时补采（避免整季几百集重复拉同一个 TMDb 条目）
//	扫描结束       → 批量补采历史遗留的「已匹配但没有演职员」的行
//
// 所有后台任务都先用 context.WithoutCancel 从请求上下文里剥出值，再套自己的超时：
// 请求被客户端取消不该中断已经开始的采集，采集也不能无限期挂着。失败一律只记
// warn，刮削/整理/扫描的主结果不受影响。
package service

import (
	"context"
	"errors"
	"fmt"
	"strings"
	"sync"
	"time"

	"go.uber.org/zap"

	"github.com/truewhile/MeBox/internal/helper"
	"github.com/truewhile/MeBox/internal/model"
)

const (
	// personCreditsSyncTimeout 是单条媒体「采集 + 补简介」的后台超时。
	// 46 人的演职员表按 250ms 串行限流约 12s，60s 留足余量又不会把任务挂死。
	personCreditsSyncTimeout = 60 * time.Second
	// personCreditsEnrichLimit 限制单条媒体补简介的人数：46 人 × 250ms 会把
	// 后台任务拖到十几秒，首屏只需要前 20 个主要演职员的简介。
	personCreditsEnrichLimit = 20
	// personBackfillLimit / personBackfillConcurrency 限制扫描后补采的规模：
	// 单次最多 200 条、并发 2，剩下的留给下一次扫描（增量推进）。
	personBackfillLimit       = 200
	personBackfillConcurrency = 2
	// personBackfillTimeout 是整批补采的后台超时：200 条 × 一次详情请求，
	// 远大于单条媒体的 60s，但必须有个上限防止后台任务永远占着限流器。
	personBackfillTimeout = 30 * time.Minute
	// personLocalActorsTimeout 是单条媒体「NFO 演员入库」的后台超时。
	// 这条路径全是本地数据库写入、没有网络请求，30s 只是防呆上限。
	personLocalActorsTimeout = 30 * time.Second
	// personLocalBackfillLimit / personLocalBackfillConcurrency 限制「老库补
	// NFO 演员」的规模：单次最多 100 条、并发 2，剩下的留给下一次扫描。
	// 100 条的 NFO 读取是纯磁盘操作，不需要 TMDb 限流。
	personLocalBackfillLimit       = 100
	personLocalBackfillConcurrency = 2
	// personLocalBackfillTimeout 是整批补采的后台超时：100 条 ×（一次 NFO 读取
	// + 几条 upsert），10 分钟是防呆上限，不是预期耗时。
	personLocalBackfillTimeout = 10 * time.Minute
)

// ErrMediaWithoutTMDbID 表示媒体行还没有 tm_db_id，没有可采集的来源。
var ErrMediaWithoutTMDbID = errors.New("media has no tmdb id")

// MediaPeopleRefreshResult 是手动刷新演职员的返回统计。
//
// Synced 是本次涉及的人员数（同一人既演又导会算两次），Relations 是写入/更新的
// 关系行数，Enriched 是补到简介/生日的人数。
type MediaPeopleRefreshResult struct {
	Synced    int `json:"synced"`
	Relations int `json:"relations"`
	Enriched  int `json:"enriched"`
}

// personCreditsMediaType 决定人员采集请求的 TMDb 端点。
//
// 有季集号一律按 tv 请求：tv 端点的 aggregate_credits 才能给出全剧演职员；
// 没有季集号时回落到调用方判断的类型（库里 movie 占多数，空值按 movie 处理）。
func personCreditsMediaType(seasonNum, episodeNum int, fallback string) string {
	if seasonNum > 0 || episodeNum > 0 {
		return "tv"
	}
	if strings.EqualFold(strings.TrimSpace(fallback), "tv") {
		return "tv"
	}
	return "movie"
}

// syncMediaCredits 同步执行「采集演职员 + 补简介」，返回采集统计与补全人数。
//
// 简介补全失败不回滚关系行、也不向上抛：关系行是主结果，简介是锦上添花。
func (s *ScraperService) syncMediaCredits(ctx context.Context, target PersonCreditsTarget) (PersonSyncResult, int, error) {
	var empty PersonSyncResult
	if s == nil || s.persons == nil {
		return empty, 0, nil
	}
	res, err := s.persons.SyncCredits(ctx, target)
	if err != nil {
		return res, 0, err
	}
	// 46 人 × 250ms 会把后台任务拖到十几秒，只补前 20 人。
	enriched, enrichErr := s.persons.EnrichMediaPeople(ctx, target.MediaID, personCreditsEnrichLimit)
	if enrichErr != nil {
		s.log.Warn("补全媒体人员简介失败",
			zap.String("media_id", target.MediaID),
			zap.Int("tmdb_id", target.TMDbID),
			zap.Error(enrichErr))
	}
	// 演职员刚刷新完，顺手把这批人的头像落到本地：新刮的片子当场就有本地头像，
	// 不用等下一轮全库补采。放在 syncMediaCredits 里而不是后台任务体里，
	// 因为「手动刷新演职员」直接调本函数、不走 runMediaCreditsSyncTask。
	if res.Cast > 0 {
		s.scheduleCastAvatarDownloads(ctx, target.MediaID)
	}
	return res, enriched, nil
}

// runMediaCreditsSyncTask 是后台任务的执行体：跑完采集并打结构化日志。
func (s *ScraperService) runMediaCreditsSyncTask(ctx context.Context, target PersonCreditsTarget) {
	res, enriched, err := s.syncMediaCredits(ctx, target)
	if err != nil {
		s.log.Warn("采集媒体演职员失败",
			zap.String("media_id", target.MediaID),
			zap.Int("tmdb_id", target.TMDbID),
			zap.String("media_type", target.MediaType),
			zap.Int("season_num", target.SeasonNum),
			zap.Int("episode_num", target.EpisodeNum),
			zap.Error(err))
		return
	}
	s.log.Debug("采集媒体演职员完成",
		zap.String("media_id", target.MediaID),
		zap.Int("tmdb_id", target.TMDbID),
		zap.String("media_type", target.MediaType),
		zap.Int("season_num", target.SeasonNum),
		zap.Int("episode_num", target.EpisodeNum),
		zap.Int("persons", res.Persons),
		zap.Int("cast", res.Cast),
		zap.Int("crew", res.Crew),
		zap.Int("enriched", enriched))
}

// scheduleCastAvatarDownloads 异步给一条媒体的前 N 位 cast 下载头像。
func (s *ScraperService) scheduleCastAvatarDownloads(ctx context.Context, mediaID string) {
	mediaID = strings.TrimSpace(mediaID)
	if s == nil || s.persons == nil || mediaID == "" {
		return
	}
	base := context.WithoutCancel(ctx)
	helper.Go(s.log, "scraper.personAvatars", func() {
		ok, failed := s.persons.DownloadMediaCastAvatars(base, mediaID, personAvatarPerMediaLimit)
		if ok > 0 || failed > 0 {
			s.log.Debug("下载媒体演员头像完成",
				zap.String("media_id", mediaID),
				zap.Int("ok", ok),
				zap.Int("failed", failed))
		}
	})
}

// scheduleMediaCreditsSync 异步采集一条媒体的演职员，绝不阻塞调用方。
//
// 调用时机：刮削/手动匹配把 tm_db_id 写进媒体行之后。这里刻意不做「已有关系行
// 就跳过」的判断——重抓时演职员表可能变短（换角、TMDb 修数据），SyncCredits
// 自带清理，正好顺手刷新。
//
// target 里的 SeasonNum / EpisodeNum 必填：单集要按集采集，填 0 会退化成
// 「整部剧的演职员写进这一集」。
func (s *ScraperService) scheduleMediaCreditsSync(ctx context.Context, target PersonCreditsTarget) {
	if s == nil || s.persons == nil || target.TMDbID <= 0 {
		return
	}
	target.MediaID = strings.TrimSpace(target.MediaID)
	if target.MediaID == "" {
		return
	}
	base := context.WithoutCancel(ctx)
	helper.Go(s.log, "scraper.personCredits", func() {
		taskCtx, cancel := context.WithTimeout(base, personCreditsSyncTimeout)
		defer cancel()
		s.runMediaCreditsSyncTask(taskCtx, target)
	})
}

// scheduleMediaCreditsSyncIfMissing 只在 media_people 为空时异步采集。
//
// 整理/重识别会重写 tm_db_id，但整季几百集共用同一个 TMDb 条目；无条件刷新会把
// TMDb 打成狗。这里把「判空」也放进后台任务，热路径只付出一次 goroutine 的代价。
func (s *ScraperService) scheduleMediaCreditsSyncIfMissing(ctx context.Context, target PersonCreditsTarget) {
	if s == nil || s.persons == nil || target.TMDbID <= 0 {
		return
	}
	target.MediaID = strings.TrimSpace(target.MediaID)
	if target.MediaID == "" {
		return
	}
	base := context.WithoutCancel(ctx)
	helper.Go(s.log, "scraper.personCreditsIfMissing", func() {
		taskCtx, cancel := context.WithTimeout(base, personCreditsSyncTimeout)
		defer cancel()
		existing, err := s.persons.CountMediaPeople(taskCtx, target.MediaID)
		if err != nil {
			s.log.Warn("检查媒体人员关系失败",
				zap.String("media_id", target.MediaID),
				zap.Int("tmdb_id", target.TMDbID),
				zap.Error(err))
			return
		}
		if existing > 0 {
			return
		}
		s.runMediaCreditsSyncTask(taskCtx, target)
	})
}

// scheduleLocalPeopleSync 异步把一条媒体的 NFO 演员灌进人员库，绝不阻塞扫描。
//
// 调用时机：扫描把媒体行写库成功后。mediaID 由调用方给出；批量新建路径上
// media.ID 可能还没回填，这时退回按 path 查 id，保证「行确实已经落库」。
// 这条路径只读 NFO、只写本地库，不依赖 TMDb key，失败也只 warn：
// 人员信息是附加项，不能影响扫描结果。
func (s *ScraperService) scheduleLocalPeopleSync(ctx context.Context, mediaID, path string, actors []nfoActor) {
	if s == nil || s.persons == nil || len(actors) == 0 {
		return
	}
	mediaID = strings.TrimSpace(mediaID)
	path = strings.TrimSpace(path)
	if mediaID == "" && (path == "" || s.repo == nil || s.repo.DB == nil) {
		return
	}
	base := context.WithoutCancel(ctx)
	helper.Go(s.log, "scraper.localPeople", func() {
		taskCtx, cancel := context.WithTimeout(base, personLocalActorsTimeout)
		defer cancel()
		id := mediaID
		if id == "" {
			id = s.mediaIDByPath(taskCtx, path)
			if id == "" {
				return
			}
		}
		res, err := s.persons.SyncLocalPeople(taskCtx, id, actors)
		if err != nil {
			s.log.Warn("入库 NFO 演员失败",
				zap.String("media_id", id),
				zap.String("path", path),
				zap.Error(err))
			return
		}
		if res.Cast > 0 {
			s.log.Debug("入库 NFO 演员完成",
				zap.String("media_id", id),
				zap.Int("cast", res.Cast))
		}
	})
}

// scheduleLocalPeopleBackfill 异步跑一次「老库补 NFO 演员」，扫描结束后调用。
//
// 为什么要有这一趟：扫描对「文件没变」的行整条跳过，这些行永远不会经过写库
// 后的 after 回调，NFO 里的演员就永远进不了人员库。补过的行已经有本地关系，
// 下一趟自动落选，所以重复扫描不会重复写入。失败只 warn：扫描主结果不受影响。
func (s *ScraperService) scheduleLocalPeopleBackfill(ctx context.Context) {
	if s == nil || s.persons == nil || s.repo == nil || s.repo.Person == nil {
		return
	}
	base := context.WithoutCancel(ctx)
	helper.Go(s.log, "scraper.localPeopleBackfill", func() {
		taskCtx, cancel := context.WithTimeout(base, personLocalBackfillTimeout)
		defer cancel()
		filled, err := s.BackfillLocalPeople(taskCtx, personLocalBackfillLimit)
		if err != nil {
			s.log.Warn("扫描后补采 NFO 演员失败", zap.Error(err))
			return
		}
		if filled > 0 {
			s.log.Info("扫描后补采 NFO 演员完成", zap.Int("media", filled))
		}
	})
}

// mediaIDByPath 按媒体路径取主键，查不到返回空串。
//
// 只为批量新建路径兜底：那条路径上 media 结构体是复制进 CreateInBatches 的，
// 调用方手里的 media.ID 可能还是空值。
func (s *ScraperService) mediaIDByPath(ctx context.Context, path string) string {
	if s == nil || s.repo == nil || s.repo.DB == nil || strings.TrimSpace(path) == "" {
		return ""
	}
	var row struct{ ID string }
	if err := s.repo.DB.WithContext(ctx).Model(&model.Media{}).
		Select("id").Where("path = ?", path).Take(&row).Error; err != nil {
		return ""
	}
	return row.ID
}

// mediaPeopleBackfillRow 是补采扫描需要的字段，避免把整行 Media 拉出来。
//
// Path 参与演职员采集的文件名可信判定，必须一起取出来。
type mediaPeopleBackfillRow struct {
	ID         string
	Path       string
	TMDbID     int `gorm:"column:tm_db_id"`
	SeasonNum  int
	EpisodeNum int
}

// BackfillMediaPeople 给「已匹配、有 tm_db_id、但没有任何关系行」的媒体补采演职员。
//
// 只做 SyncMediaCredits，不补简介：批量场景下逐人 250ms 会把一批 200 条拖成几小时。
// 失败逐条记 warn 并继续——一条片没人不该中断整批。返回本次真正采到人的媒体条数。
func (s *ScraperService) BackfillMediaPeople(ctx context.Context, limit, concurrency int) (int, error) {
	if s == nil || s.persons == nil || s.repo == nil || s.repo.DB == nil {
		return 0, nil
	}
	if limit <= 0 {
		limit = personBackfillLimit
	}
	if concurrency <= 0 {
		concurrency = personBackfillConcurrency
	}
	rows := make([]mediaPeopleBackfillRow, 0, limit)
	// 候选判定不能用「media_people 里有没有行」：NFO 入库会先写一批 cast 关系
	// （persons.source='local'、tmdb_person_id 为空），这条媒体就会因为「已有
	// 关系行」被永久排除，TMDb credits 一次都跑不到——没有 crew、没有人绑到
	// TMDb、也没有头像，而且之后每次扫描都不会再被选中。
	//
	// 所以判定改成「没有任何一行绑到 TMDb 来源的人员」：只有 TMDb 采集（credits
	// 或收养）写过关系才算采过。NOT EXISTS 子查询里先用 media_people(media_id)
	// 索引探测该媒体的关系行，再按 persons 主键 JOIN，不对 persons / media_people
	// 做全表扫描；写成 `person_id IN (SELECT ...)` 会让 SQLite 走逐行子查询。
	err := s.repo.DB.WithContext(ctx).Model(&model.Media{}).
		Select("id, path, tm_db_id, season_num, episode_num").
		Where("scrape_status = ? AND tm_db_id > 0", "matched").
		Where(`NOT EXISTS (
			SELECT 1 FROM media_people AS mp
			JOIN persons AS p ON p.id = mp.person_id
			WHERE mp.media_id = media.id AND p.source = ?
		)`, model.PersonSourceTMDB).
		Order("year DESC, id ASC").
		Limit(limit).
		Scan(&rows).Error
	if err != nil {
		return 0, fmt.Errorf("query media missing people: %w", err)
	}
	if len(rows) == 0 {
		return 0, nil
	}

	sem := make(chan struct{}, concurrency)
	var wg sync.WaitGroup
	var mu sync.Mutex
	synced := 0
	for _, row := range rows {
		row := row
		wg.Add(1)
		sem <- struct{}{}
		go func() {
			defer wg.Done()
			defer func() { <-sem }()
			mediaType := personCreditsMediaType(row.SeasonNum, row.EpisodeNum, "")
			res, syncErr := s.persons.SyncCredits(ctx, PersonCreditsTarget{
				MediaID:    row.ID,
				MediaPath:  row.Path,
				TMDbID:     row.TMDbID,
				MediaType:  mediaType,
				SeasonNum:  row.SeasonNum,
				EpisodeNum: row.EpisodeNum,
			})
			if syncErr != nil {
				s.log.Warn("补采媒体演职员失败",
					zap.String("media_id", row.ID),
					zap.Int("tmdb_id", row.TMDbID),
					zap.String("media_type", mediaType),
					zap.Error(syncErr))
				return
			}
			if res.Cast+res.Crew == 0 {
				return
			}
			mu.Lock()
			synced++
			mu.Unlock()
		}()
	}
	wg.Wait()
	return synced, nil
}

// scheduleMediaPeopleBackfill 异步跑一次批量补采，扫描结束后调用。
func (s *ScraperService) scheduleMediaPeopleBackfill(ctx context.Context) {
	if s == nil || s.persons == nil || s.tmdb == nil || !s.tmdb.Enabled() {
		return
	}
	base := context.WithoutCancel(ctx)
	helper.Go(s.log, "scraper.personBackfill", func() {
		taskCtx, cancel := context.WithTimeout(base, personBackfillTimeout)
		defer cancel()
		synced, err := s.BackfillMediaPeople(taskCtx, personBackfillLimit, personBackfillConcurrency)
		if err != nil {
			s.log.Warn("扫描后补采媒体人员失败", zap.Error(err))
			return
		}
		if synced > 0 {
			s.log.Info("扫描后补采媒体人员完成", zap.Int("media", synced))
		}
		// 顺带把「有远程地址但本地还没下载」的头像补一批（每次最多 50 人，
		// 剩下的留给下一次扫描，增量推进，不一次打完 2500+ 人）。
		if ok, failed := s.persons.DownloadMissingAvatars(taskCtx, personAvatarBatchLimit); ok > 0 || failed > 0 {
			s.log.Info("扫描后补采人员头像完成", zap.Int("ok", ok), zap.Int("failed", failed))
		}
	})
}

// RefreshMediaPeople 同步采集一条媒体的演职员并补前 20 人的简介。
//
// 这是运维/验证用的手动入口（POST /api/media/:id/people/refresh）：调用方拿到的是
// 本次真实的落库统计，不经过任何后台队列。
func (s *ScraperService) RefreshMediaPeople(ctx context.Context, mediaID string) (MediaPeopleRefreshResult, error) {
	var out MediaPeopleRefreshResult
	if s == nil || s.repo == nil || s.repo.Media == nil {
		return out, errors.New("scraper unavailable")
	}
	if s.persons == nil {
		return out, errors.New("person sync unavailable")
	}
	mediaID = strings.TrimSpace(mediaID)
	if mediaID == "" {
		return out, ErrMediaNotFound
	}
	media, err := s.repo.Media.FindByID(ctx, mediaID)
	if err != nil {
		return out, fmt.Errorf("find media %s: %w", mediaID, err)
	}
	if media == nil {
		return out, ErrMediaNotFound
	}
	if media.TMDbID <= 0 {
		return out, ErrMediaWithoutTMDbID
	}
	mediaType := personCreditsMediaType(media.SeasonNum, media.EpisodeNum, "")
	res, enriched, err := s.syncMediaCredits(ctx, PersonCreditsTarget{
		MediaID:    media.ID,
		MediaPath:  media.Path,
		TMDbID:     media.TMDbID,
		MediaType:  mediaType,
		SeasonNum:  media.SeasonNum,
		EpisodeNum: media.EpisodeNum,
	})
	out.Synced = res.Persons
	out.Relations = res.Cast + res.Crew
	out.Enriched = enriched
	if err != nil {
		return out, fmt.Errorf("sync media credits %s: %w", media.ID, err)
	}
	return out, nil
}

// schedulePersonSyncForReclassifiedPath 处理「目录重识别改了 path 与 tm_db_id」的情况：
// 新路径才对应落库后的行，按路径找回 id 再决定要不要补采。
//
// 查询失败（行不存在/已删）直接返回：重识别本身已经成功，人员采集只是附加步骤。
func (o *OrganizerService) schedulePersonSyncForReclassifiedPath(ctx context.Context, path string) {
	if o == nil || o.scraper == nil || o.repo == nil || o.repo.DB == nil {
		return
	}
	path = strings.TrimSpace(path)
	if path == "" {
		return
	}
	var row mediaPeopleBackfillRow
	err := o.repo.DB.WithContext(ctx).Model(&model.Media{}).
		Select("id, path, tm_db_id, season_num, episode_num").
		Where("path = ?", path).
		Take(&row).Error
	if err != nil || row.TMDbID <= 0 {
		return
	}
	o.scraper.scheduleMediaCreditsSyncIfMissing(ctx, PersonCreditsTarget{
		MediaID:    row.ID,
		MediaPath:  row.Path,
		TMDbID:     row.TMDbID,
		MediaType:  personCreditsMediaType(row.SeasonNum, row.EpisodeNum, ""),
		SeasonNum:  row.SeasonNum,
		EpisodeNum: row.EpisodeNum,
	})
}
