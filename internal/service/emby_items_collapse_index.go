package service

import (
	"context"
	"sync/atomic"

	"go.uber.org/zap"
	"sync"
	"time"

	"gorm.io/gorm"

	"github.com/truewhile/MeBox/internal/model"
)

// collapsedIndex 是「某库 + 某排序 + 某过滤条件」下折叠之后的卡片顺序表。
//
// 只存代表行的 ID，不存 DTO：卡片里的图片地址是按请求 Host 动态生成的，
// 缓存整份响应会让用户换网络之后拿到指向旧地址的链接。
type collapsedIndex struct {
	IDs   []string
	Built time.Time
}

var collapsedIndexStore = struct {
	mu    sync.Mutex
	items map[string]collapsedIndex
}{items: make(map[string]collapsedIndex)}

const (
	// collapsedIndexStoreLimit 是缓存条目数上限：超限时先清过期，再淘汰最旧的一条
	// （原先整表丢弃，会把正在浏览的库一起清掉，造成重建抖动）。
	//
	// 一条的大小取决于该库的卡片数：3127 张卡约 206 KB，
	// 小库几十 KB。实际只会缓存「正在浏览的库 + 正在用的排序」，
	// 典型 2 个条目 ≈ 400 KB。
	//
	// 上限取 100 而不是 2000：后者在极端情况下（15 个库 × 多种排序）
	// 能涨到 400 MB，而 MeBox 进程本身才 70 MB。100 条封顶约 20 MB，
	// 正常使用永远碰不到，碰到就整体清空，保证内存不缓慢爬升。
	collapsedIndexStoreLimit = 100
	// collapsedIndexTTL 与媒体列表缓存同量级。太长会让新入库的条目迟迟
	// 不出现，太短则每次都要重扫全库。
	collapsedIndexTTL = 2 * time.Minute
	// collapsedIndexBuildTimeout 是单次「现扫全库建表」的上限。
	// 构建与调用方的取消解耦，给足时间；超过它说明库异常大，交给下次请求重试。
	collapsedIndexBuildTimeout = 60 * time.Second
)

// collapseIndexKey 用「结果集维度」做 key：同一次浏览的每一页只有
// StartIndex / Limit 不同，所以这里不含这两个参数，让所有分页共享同一份顺序表。
//
// 但搜索词、过滤条件、条目类型一旦不同就是另一个结果集，必须分开缓存——
// 曾经只按「库 + 用户 + 排序」做 key，结果 SearchTerm 不存在的词也返回整库总数，
// Filters=IsUnplayed 拿到的是无过滤的顺序表（实测复现，2026-12-23）。
func (e *EmbyService) collapseIndexKey(p ItemsParams, order, visibilityKey string) string {
	// visibilityKey 必须一起进 key：顺序表是带可见性过滤建出来的，
	// 只按 UserID 做 key 会让「关掉 NSFW 后仍看得到」这类问题长期存在。
	//
	// 原始 SortBy / SortOrder 不进 key：它们已经决定性地推出了 order 串，
	// 两个不同的写法（DateCreated / DateCreated,SortName）解析出同一个 ORDER BY
	// 时结果集完全相同。留着原始串只会让「按同一顺序但写法不同」的请求各建一份，
	// 也让预热几乎永远命中不了真实客户端请求。
	scoped := p
	scoped.SortBy = ""
	scoped.SortOrder = ""
	return embyItemsScopeKey("collapse-index-v4", scoped, order, "vis:"+visibilityKey)
}

func cachedCollapseIndex(key string) (collapsedIndex, bool) {
	collapsedIndexStore.mu.Lock()
	defer collapsedIndexStore.mu.Unlock()
	entry, ok := collapsedIndexStore.items[key]
	if !ok {
		return collapsedIndex{}, false
	}
	if time.Since(entry.Built) > collapsedIndexTTL {
		delete(collapsedIndexStore.items, key)
		return collapsedIndex{}, false
	}
	return entry, true
}

func rememberCollapseIndex(key string, ids []string) {
	if len(ids) == 0 {
		return
	}
	collapsedIndexStore.mu.Lock()
	defer collapsedIndexStore.mu.Unlock()
	now := time.Now()
	// 先把过期的清掉，腾出真实可用的容量。
	for k, entry := range collapsedIndexStore.items {
		if now.Sub(entry.Built) > collapsedIndexTTL {
			delete(collapsedIndexStore.items, k)
		}
	}
	// 仍然超限就淘汰「最久没重建」的那一条。
	//
	// 原先是整表丢弃：客户端一边翻页一边搜索时很容易把条目顶满，
	// 一次清空连正在浏览的库也清掉了，下个请求又得重建（有落库兜底，但会抖）。
	// 逐条淘汰把这个抖动限制在「最旧的那一条」。
	if len(collapsedIndexStore.items) >= collapsedIndexStoreLimit {
		oldestKey := ""
		var oldestAt time.Time
		for k, entry := range collapsedIndexStore.items {
			if oldestKey == "" || entry.Built.Before(oldestAt) {
				oldestKey, oldestAt = k, entry.Built
			}
		}
		if oldestKey != "" {
			delete(collapsedIndexStore.items, oldestKey)
		}
	}
	collapsedIndexStore.items[key] = collapsedIndex{IDs: ids, Built: now}
}

// collapsedIndexGeneration 在每次失效时自增。
//
// 用来识别「构建过程中库变了」：构建开始记下代数，写回内存/数据库前再比一次，
// 不一致就丢弃这次结果。否则一次扫描刚好落在「算完 → 写回」之间时，
// 旧顺序表会被写回去，失效被彻底吞掉（新片要等到 TTL 才出现）。
var collapsedIndexGeneration atomic.Uint64

// invalidateCollapseIndex 在库发生变更（扫描入库、删除、刮削）后丢弃顺序表。
//
// 数据库副本的清理是**去抖**的：watcher 每入库一个文件都会调到这里，
// 若每次都整表 DELETE，批量拷片就是几百次「清空 + 下一次列表请求重扫全库」，
// 还会与写入争 SQLite 写锁。这里合并成 collapsePurgeDelay 窗口内一次。
func invalidateCollapseIndex(db *gorm.DB) {
	collapsedIndexGeneration.Add(1)
	collapsedIndexStore.mu.Lock()
	collapsedIndexStore.items = make(map[string]collapsedIndex)
	collapsedIndexStore.mu.Unlock()
	// 「库里是否含剧集结构内容」同样只在库变动时才会变，一并失效。
	invalidateEpisodicContentCache()
	scheduleCollapseIndexPurge(db)
}

const collapsePurgeDelay = 3 * time.Second

var collapsePurge = struct {
	mu      sync.Mutex
	pending *time.Timer
}{}

// scheduleCollapseIndexPurge 在 collapsePurgeDelay 之后清一次数据库副本；
// 窗口内的多次调用只保留第一次的定时器（合并）。
func scheduleCollapseIndexPurge(db *gorm.DB) {
	if db == nil {
		return
	}
	collapsePurge.mu.Lock()
	defer collapsePurge.mu.Unlock()
	if collapsePurge.pending != nil {
		return
	}
	// 记下失效时刻：只清这之前建的表，窗口内新建的必须保留。
	cutoff := time.Now()
	collapsePurge.pending = time.AfterFunc(collapsePurgeDelay, func() {
		collapsePurge.mu.Lock()
		collapsePurge.pending = nil
		collapsePurge.mu.Unlock()
		// 用独立 context：这里已经脱离请求，取消的信号不该让清理失败。
		purgeCollapseIndexDBBefore(context.Background(), db, cutoff)
	})
}

const (
	// collapsedIndexDBRetention 是持久化副本的保留时长。搜索词、过滤条件会
	// 产生很多 scope，不淘汰会把表撑大；顺序表重建一次约 1 秒，
	// 所以宁可淘汰得早一点。
	collapsedIndexDBRetention = 24 * time.Hour
	// collapsedIndexDBBatch 是批量写入时每条语句的行数。
	collapsedIndexDBBatch = 500
)

// loadCollapseIndex 从数据库读回顺序表，命中返回 true。
func (e *EmbyService) loadCollapseIndex(ctx context.Context, key string) ([]string, bool) {
	if e == nil || e.repo == nil || e.repo.DB == nil {
		return nil, false
	}
	var rows []model.EmbyCollapseIndex
	// 只认新鲜的表：持久化副本若长期没被重建（例如库里再没发生过扫描），
	// 旧顺序表会一直命中，等于把过期数据焊死。超过保留期就当作未命中重扫。
	if err := e.repo.DB.WithContext(ctx).
		Where("scope_key = ? AND built_at > ?", key, time.Now().Add(-collapsedIndexDBRetention)).
		Order("position ASC").
		Find(&rows).Error; err != nil || len(rows) == 0 {
		return nil, false
	}
	ids := make([]string, 0, len(rows))
	for i := range rows {
		ids = append(ids, rows[i].MediaID)
	}
	return ids, true
}

// saveCollapseIndex 把顺序表写回数据库。失败只放弃持久化，不影响本次响应。
func (e *EmbyService) saveCollapseIndex(ctx context.Context, key, libraryID string, ids []string) {
	if e == nil || e.repo == nil || e.repo.DB == nil || len(ids) == 0 {
		return
	}
	// 用脱离请求取消的 context：客户端翻页中断不该让刚扫出来的顺序表白算。
	writeCtx, cancel := context.WithTimeout(context.WithoutCancel(ctx), 10*time.Second)
	defer cancel()
	db := e.repo.DB.WithContext(writeCtx)
	built := time.Now()
	rows := make([]model.EmbyCollapseIndex, 0, len(ids))
	for i, id := range ids {
		rows = append(rows, model.EmbyCollapseIndex{
			ScopeKey:  key,
			Position:  i,
			MediaID:   id,
			LibraryID: libraryID,
			BuiltAt:   built,
		})
	}
	// 先删同 scope 再插，两步放进同一事务：否则中途失败会留下「半套行」，
	// 列表按残缺顺序表分页会直接少卡，直到内存 TTL 或下次重建。
	if err := db.Transaction(func(tx *gorm.DB) error {
		if err := tx.Where("scope_key = ?", key).Delete(&model.EmbyCollapseIndex{}).Error; err != nil {
			return err
		}
		return tx.CreateInBatches(rows, collapsedIndexDBBatch).Error
	}); err != nil {
		e.logWarn("collapse index persist failed",
			zap.String("scope", key[:12]), zap.Int("rows", len(rows)), zap.Error(err))
		return
	}
	_ = db.Where("built_at < ?", built.Add(-collapsedIndexDBRetention)).
		Delete(&model.EmbyCollapseIndex{}).Error
}

// purgeCollapseIndexDB 清空持久化副本。库有变动（扫描、删除、归组变化）时
// 必须清掉，否则旧顺序表会让新入库的条目一直不出现。
func purgeCollapseIndexDB(ctx context.Context, db *gorm.DB) {
	if db == nil {
		return
	}
	_ = db.WithContext(ctx).
		Session(&gorm.Session{AllowGlobalUpdate: true}).
		Delete(&model.EmbyCollapseIndex{}).Error
}

// purgeCollapseIndexDBBefore 只删除 cutoff 之前建的行。
//
// 清理是去抖的（见 scheduleCollapseIndexPurge）：从「失效发生」到「真正执行」
// 之间有 3 秒窗口，期间已完成的构建是新数据，不能一起删——否则刚建好的顺序表
// 会被自己的清理动作清空，之后每个请求都要重扫全库（实测出现过整表被清空、
// 落库形同虚设）。用 built_at 做水位线即可精确区分。
func purgeCollapseIndexDBBefore(ctx context.Context, db *gorm.DB, cutoff time.Time) {
	if db == nil {
		return
	}
	_ = db.WithContext(ctx).
		Where("built_at <= ?", cutoff).
		Delete(&model.EmbyCollapseIndex{}).Error
}

// collapseIndexColumns 是构建折叠顺序表时只需要读取的列。
//
// 折叠判定（mediaVersionKey）与代表行择优（preferMediaVersion）只用到这些字段：
// 路径与集号决定分组，tm_db_id / bangumi_id / 标题 / 年份决定同组，
// width / size_bytes / created_at 决定组内留哪一行当代表。
// overview、genres、poster_url 这类大字段（TEXT 列）完全不参与判定，
// 整行读取只会白白解构：4201 行 × 几十列，冷启动实测占掉大半时间。
const collapseIndexColumns = "id, library_id, path, season_num, episode_num, " +
	"episode_fraction, tm_db_id, bangumi_id, title, original_name, year, " +
	"strm_url, width, size_bytes, created_at"

// collapseIndexIDs 扫一遍符合条件的行，按折叠规则算出「卡片代表行 ID」的顺序表。
//
// 与 collapseMediaVersionPage 的区别只有两点：只取必要列，且只保留代表行 ID
// （列表页用不到合并后的其它字段）。分组与择优逻辑与折叠列表完全一致，
// 保证缓存命中与未命中时卡片是同一张、指向同一个文件。
func (e *EmbyService) collapseIndexIDs(ctx context.Context, q *gorm.DB, order string, rawTotal int) ([]string, error) {
	if rawTotal <= 0 {
		return nil, nil
	}
	var rows []model.Media
	if err := q.Session(&gorm.Session{}).
		Select(collapseIndexColumns).
		Order(order).
		Limit(rawTotal).
		Find(&rows).Error; err != nil {
		return nil, err
	}
	reps := make([]model.Media, 0, len(rows))
	indexByKey := make(map[string]int, len(rows))
	for i := range rows {
		row := &rows[i]
		key := e.mediaVersionKey(ctx, row)
		if key == "" {
			reps = append(reps, *row)
			continue
		}
		if idx, ok := indexByKey[key]; ok {
			if preferMediaVersion(*row, reps[idx]) {
				reps[idx] = *row
			}
			continue
		}
		indexByKey[key] = len(reps)
		reps = append(reps, *row)
	}
	ids := make([]string, 0, len(reps))
	for i := range reps {
		ids = append(ids, reps[i].ID)
	}
	return ids, nil
}

// loadCollapseIndexCached 按「内存 → 数据库」顺序取顺序表，命中就顺手回填内存。
// 用于列表分支在真正构建之前判断能否省掉 q.Count。
func (e *EmbyService) loadCollapseIndexCached(ctx context.Context, key string) ([]string, bool) {
	if entry, ok := cachedCollapseIndex(key); ok {
		return entry.IDs, true
	}
	if ids, ok := e.loadCollapseIndex(ctx, key); ok {
		rememberCollapseIndex(key, ids)
		return ids, true
	}
	return nil, false
}

// episodicContentCacheTTL 是「电影库里是否含剧集结构内容」的缓存时长。
// 结果是一个库级布尔值，只有在扫描/删除后才可能变化，5 分钟足够保守。
const episodicContentCacheTTL = 5 * time.Minute

type episodicContentEntry struct {
	has   bool
	built time.Time
}

var episodicContentStore = struct {
	mu    sync.Mutex
	items map[string]episodicContentEntry
}{items: make(map[string]episodicContentEntry)}

func lookupEpisodicContentCache(libraryID string) (bool, bool) {
	episodicContentStore.mu.Lock()
	defer episodicContentStore.mu.Unlock()
	entry, ok := episodicContentStore.items[libraryID]
	if !ok || time.Since(entry.built) > episodicContentCacheTTL {
		if ok {
			delete(episodicContentStore.items, libraryID)
		}
		return false, false
	}
	return entry.has, true
}

func rememberEpisodicContentCache(libraryID string, has bool) {
	episodicContentStore.mu.Lock()
	defer episodicContentStore.mu.Unlock()
	episodicContentStore.items[libraryID] = episodicContentEntry{has: has, built: time.Now()}
}

func invalidateEpisodicContentCache() {
	episodicContentStore.mu.Lock()
	defer episodicContentStore.mu.Unlock()
	episodicContentStore.items = make(map[string]episodicContentEntry)
}

// collapseIndexFor 返回该查询条件下折叠后的卡片顺序。三级来源，从快到慢：
//
//	① 进程内缓存（命中即返回，避免每页都读库）
//	② 数据库里的持久化副本（重启、TTL 过期后仍能直接读回，不用重扫全库）
//	③ 现扫全库（首次或刚扫过库），算完写回内存与数据库
//
// 用 singleflight 合并并发的首次构建：多个客户端同时翻页时只让第一个真的去扫，
// 其余等同一份结果，避免 N 个请求各扫一遍全库。
func (e *EmbyService) collapseIndexFor(ctx context.Context, q *gorm.DB, order string, rawTotal int, key, libraryID string) ([]string, error) {
	if entry, ok := cachedCollapseIndex(key); ok {
		return entry.IDs, nil
	}
	if ids, ok := e.loadCollapseIndex(ctx, key); ok {
		rememberCollapseIndex(key, ids)
		return ids, nil
	}
	value, err, _ := e.collapseIndexFlight.Do(key, func() (any, error) {
		// 构建用「脱离调用方取消」的 ctx：singleflight 会把这一个结果交给所有等待者，
		// 若沿用第一个调用方的 ctx，客户端一中途断开，其他等待者会一起收到
		// context canceled（并发实测能复现）。这里给构建自己一个上限。
		buildCtx, cancel := context.WithTimeout(context.WithoutCancel(ctx), collapsedIndexBuildTimeout)
		defer cancel()
		ctx := buildCtx
		// q 是用调用方 ctx 建的，必须重绑：否则构建里的 SQL 仍受调用方取消失控，
		// singleflight 的其他等待者会被一起中断（并发实测能复现 context canceled）。
		if q != nil {
			q = q.WithContext(buildCtx)
		}
		if entry, ok := cachedCollapseIndex(key); ok {
			return entry.IDs, nil
		}
		// 等锁期间别的请求可能已经建好并落库，再查一次数据库省一次全库扫描。
		if ids, ok := e.loadCollapseIndex(ctx, key); ok {
			rememberCollapseIndex(key, ids)
			return ids, nil
		}
		generation := collapsedIndexGeneration.Load()
		started := time.Now()
		ids, buildErr := e.collapseIndexIDs(ctx, q, order, rawTotal)
		if buildErr != nil {
			return nil, buildErr
		}
		cleared := time.Since(started)
		// 构建期间库变了：这次结果只服务当前请求，不写回缓存/数据库。
		if collapsedIndexGeneration.Load() != generation {

			e.logWarn("collapse index discarded (library changed during build)",
				zap.String("library", libraryID), zap.Int("cards", len(ids)))
			return ids, nil
		}
		rememberCollapseIndex(key, ids)
		persistStart := time.Now()
		e.saveCollapseIndex(ctx, key, libraryID, ids)
		// 首次构建耗时记一条：默认日志级别下不输出，排查时把级别调到 info 即可。
		e.logInfo("collapse index rebuilt",
			zap.String("library", libraryID),
			zap.String("scope", key[:12]),
			zap.Int("cards", len(ids)),
			zap.Int("raw_total", rawTotal),
			zap.Duration("scan_cost", cleared),
			zap.Duration("persist_cost", time.Since(persistStart)))
		return ids, nil
	})
	if err != nil {
		return nil, err
	}
	ids, _ := value.([]string)
	return ids, nil
}

// mediaByIDsInOrder 按给定顺序取回媒体行。
// GORM 的 IN 查询不保证顺序，这里按传入的 ID 序列重排，
// 保证客户端拿到的卡片顺序与折叠顺序表一致。
func (e *EmbyService) mediaByIDsInOrder(ctx context.Context, ids []string) ([]model.Media, error) {
	if len(ids) == 0 {
		return nil, nil
	}
	var rows []model.Media
	if err := e.repo.DB.WithContext(ctx).Model(&model.Media{}).Where("id IN ?", ids).Find(&rows).Error; err != nil {
		return nil, err
	}
	byID := make(map[string]model.Media, len(rows))
	for _, row := range rows {
		byID[row.ID] = row
	}
	out := make([]model.Media, 0, len(ids))
	for _, id := range ids {
		if row, ok := byID[id]; ok {
			out = append(out, row)
		}
	}
	return out, nil
}
func (e *EmbyService) logWarn(msg string, fields ...zap.Field) {
	if e != nil && e.log != nil {
		e.log.Warn(msg, fields...)
	}
}

// logInfo / logWarn 是给缓存链路用的安全日志：e.log 可能为 nil（测试里常传 Nop 或 nil）。
func (e *EmbyService) logInfo(msg string, fields ...zap.Field) {
	if e != nil && e.log != nil {
		e.log.Info(msg, fields...)
	}
}
