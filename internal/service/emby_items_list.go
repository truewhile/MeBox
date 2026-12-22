package service

import (
	"context"
	"fmt"
	"sort"
	"strings"
	"time"

	"gorm.io/gorm"

	"github.com/truewhile/MeBox/internal/model"
	"github.com/truewhile/MeBox/internal/repository"
)

func (e *EmbyService) mediaItems(ctx context.Context, p ItemsParams) (map[string]any, error) {
	// kind 带版本号：旧缓存里存的是未折叠的 TotalRecordCount，以及深翻时的空页
	// （见下方折叠分页逻辑）。升级后不能再命中，否则要等 TTL 过期才恢复正常。
	cacheKey := e.embyItemsCacheKey("items-v2", p)
	var cached embyItemsCacheValue
	if e.cache != nil && e.cache.GetJSON(ctx, cacheKey, &cached) {
		return map[string]any{"Items": cached.Items, "TotalRecordCount": cached.TotalRecordCount, "StartIndex": cached.StartIndex}, nil
	}
	q := embyPrimaryMediaOnly(e.repo.DB.WithContext(ctx).Model(&model.Media{}))
	q = e.applyUserMediaVisibility(ctx, q, p.UserID)
	if p.ParentID != "" {
		q = q.Where("library_id IN ? OR series_id = ?", e.mergedLibraryIDs(ctx, p.ParentID), p.ParentID)
	}
	if p.SearchTerm != "" {
		// ILIKE（PostgreSQL）/ LIKE（SQLite）由方言决定，避免换库后搜索词
		// 大小写不匹配就搜不到结果。
		likeOp := repository.LikeOperator(e.repo.DB)
		term := "%" + p.SearchTerm + "%"
		q = q.Where("title "+likeOp+" ? OR original_name "+likeOp+" ?", term, term)
	}
	if containsEmbyFilter(p.Filters, "IsFavorite") {
		if strings.TrimSpace(p.UserID) == "" {
			return map[string]any{"Items": []map[string]any{}, "TotalRecordCount": int64(0), "StartIndex": p.StartIndex}, nil
		}
		q = q.Joins("JOIN favorites ON favorites.media_id = media.id AND favorites.user_id = ? AND favorites.deleted_at IS NULL", p.UserID)
	}
	resumeFilter := containsEmbyFilter(p.Filters, "IsResumable")
	if resumeFilter {
		if strings.TrimSpace(p.UserID) == "" {
			return map[string]any{"Items": []map[string]any{}, "TotalRecordCount": int64(0), "StartIndex": p.StartIndex}, nil
		}
		q = q.Joins(`JOIN (
			SELECT media_id, MAX(watched_at) AS watched_at
			FROM playback_histories
			WHERE user_id = ? AND completed = ? AND position_ms > 0
			GROUP BY media_id
		) AS resume ON resume.media_id = media.id`, p.UserID, false)
	}
	filterBySeasonNumbers := true
	parentKnownNonEpisodic := false
	if p.ParentID != "" {
		if episodic, err := e.libraryIsEpisodic(ctx, p.ParentID); err == nil && !episodic {
			filterBySeasonNumbers = false
			parentKnownNonEpisodic = true
		}
	}
	if parentKnownNonEpisodic && containsItemType(p.IncludeItemTypes, "Episode") && !containsItemType(p.IncludeItemTypes, "Movie") {
		return emptyItemsEnvelope(p.StartIndex), nil
	}
	if filterBySeasonNumbers && containsItemType(p.IncludeItemTypes, "Movie") && !containsItemType(p.IncludeItemTypes, "Episode") {
		q = e.filterMovieItems(ctx, q)
	}
	if parentKnownNonEpisodic && containsItemType(p.IncludeItemTypes, "Movie") && !containsItemType(p.IncludeItemTypes, "Episode") {
		q = filterLikelyEpisodicPathsFromMovieQuery(q)
	}
	if filterBySeasonNumbers && containsItemType(p.IncludeItemTypes, "Episode") && !containsItemType(p.IncludeItemTypes, "Movie") {
		q = e.filterEpisodeItems(ctx, q)
	}

	var total int64
	if err := q.Count(&total).Error; err != nil {
		return nil, err
	}
	desc := !strings.EqualFold(firstCSVValue(p.SortOrder), "Ascending")
	order := mediaReleaseOrderSQL(true)
	orderIncludesDirection := true
	switch primarySupportedEmbySort(p.SortBy, resumeFilter) {
	case "sortname", "name":
		order = "media.title"
		orderIncludesDirection = false
	case "premieredate", "productionyear":
		order = mediaReleaseOrderSQL(desc)
	case "datecreated", "datelastmediaadded", "datelastcontentadded":
		order = "media.created_at"
		orderIncludesDirection = false
	case "dateplayed":
		order = "resume.watched_at"
		orderIncludesDirection = false
	case "communityrating":
		order = "media.rating"
		orderIncludesDirection = false
	}
	if !orderIncludesDirection && strings.EqualFold(firstCSVValue(p.SortOrder), "Descending") {
		if !strings.HasSuffix(order, " desc") {
			order = order + " desc"
		}
	}

	// 折叠把多行合成一张卡，未折叠的行数不能当作分页依据：
	// 强制窗口（StartIndex + 4×Limit 行）在折叠率 1.33 下只撑得到
	// StartIndex≈7×Limit，再往后取不满一页、越过折叠区之后整页为空 ——
	// YAMBY / Infuse 这类每页 20 条的客户端翻到一百多条就再没有下一页。
	// 这里改成「按批补取、边折叠边判断是否够本页」，总数也按卡片口径统计。
	collapseVersions := e.shouldCollapseMediaVersions(ctx, p)
	var rows []model.Media
	if collapseVersions {
		// 折叠后的卡片总数与分页位置无关，但算一次要扫全表的 11 列并在 Go 侧
		// 逐行算版本键（里番库 4201 行实测 ~1.5s）。按「过滤条件（不含分页）」缓存，
		// 客户端逐页翻时只有第一页付这笔钱，后续页直接复用。
		totalProbe := p
		totalProbe.StartIndex = 0
		totalProbe.Limit = 0
		totalKey := e.embyItemsCacheKey("items-v2-total", totalProbe)
		orderKey := e.embyItemsCacheKey("items-v2-order", totalProbe)
		ttl := time.Duration(e.mediaCacheTTLSeconds()) * time.Second

		// 折叠后的卡片顺序也缓存：不同 StartIndex 共享同一份顺序，后续页只需
		// 按 id 取当页的 20 行，不必再从头折叠一遍全表。
		var orderedIDs []string
		orderCached := false
		if e.cache != nil {
			orderCached = e.cache.GetJSON(ctx, orderKey, &orderedIDs) && len(orderedIDs) > 0
		}
		if orderCached {
			total = int64(len(orderedIDs))
			start := p.StartIndex
			if start < len(orderedIDs) {
				end := minInt(start+p.Limit, len(orderedIDs))
				pageIDs := orderedIDs[start:end]
				var fetched []model.Media
				if err := e.repo.DB.WithContext(ctx).Where("media.id IN ?", pageIDs).Find(&fetched).Error; err != nil {
					return nil, err
				}
				byID := make(map[string]model.Media, len(fetched))
				for _, m := range fetched {
					byID[m.ID] = m
				}
				rows = make([]model.Media, 0, len(pageIDs))
				for _, pageID := range pageIDs {
					if m, ok := byID[pageID]; ok {
						rows = append(rows, m)
					}
				}
			}
			if e.cache != nil {
				e.cache.SetJSON(ctx, totalKey, total, ttl)
			}
		} else {
			// 未命中：全量折叠一次（limit=0 表示取到行尾），结果同时作为当页数据源。
			all, _, err := e.collapseMediaVersionPage(ctx, q, order, 0, 0, int(total))
			if err != nil {
				return nil, err
			}
			orderedIDs = make([]string, 0, len(all))
			for i := range all {
				orderedIDs = append(orderedIDs, all[i].ID)
			}
			total = int64(len(all))
			rows = pageSlice(all, p.StartIndex, p.Limit)
			if e.cache != nil {
				e.cache.SetJSON(ctx, orderKey, orderedIDs, ttl)
				e.cache.SetJSON(ctx, totalKey, total, ttl)
			}
		}
	} else if err := q.Order(order).Offset(p.StartIndex).Limit(p.Limit).Find(&rows).Error; err != nil {
		return nil, err
	}
	items, err := e.payloadsForMedia(ctx, rows, p.UserID)
	if err != nil {
		return nil, err
	}
	out := map[string]any{"Items": items, "TotalRecordCount": total, "StartIndex": p.StartIndex}
	if e.cache != nil {
		e.cache.SetJSON(ctx, cacheKey, embyItemsCacheValue{Items: items, TotalRecordCount: total, StartIndex: p.StartIndex}, time.Duration(e.mediaCacheTTLSeconds())*time.Second)
	}
	return out, nil
}

func (e *EmbyService) episodeItems(ctx context.Context, rows []model.Media, p ItemsParams) (map[string]any, error) {
	rows = e.filterMediaRowsForUser(ctx, rows, p.UserID)
	// rows 可能来自 series 分组的内存 memo（embySeriesGroup.Episodes）。过滤必须
	// 分配新切片：就地复用 rows[:0] 会覆写 memo 里的元素，让后续请求看到被前一次
	// 过滤污染的剧集列表（例如按季筛选一次之后，特别篇就从缓存分组里消失了）。
	if p.SeasonIndex != nil {
		filtered := make([]model.Media, 0, len(rows))
		for i := range rows {
			if embyRowMatchesSeasonIndex(&rows[i], p.SeasonIndex) {
				filtered = append(filtered, rows[i])
			}
		}
		rows = filtered
	}
	if p.SearchTerm != "" {
		needle := strings.ToLower(p.SearchTerm)
		filtered := make([]model.Media, 0, len(rows))
		for i := range rows {
			if strings.Contains(strings.ToLower(rows[i].Title), needle) || strings.Contains(strings.ToLower(rows[i].OriginalName), needle) {
				filtered = append(filtered, rows[i])
			}
		}
		rows = filtered
	}
	// sort.SliceStable 同样会就地重排：先拷贝一份，避免把 memo 分组里的剧集顺序
	// 按每次请求的分页/筛选结果固定下来。
	rows = append([]model.Media(nil), rows...)
	sort.SliceStable(rows, func(i, j int) bool {
		if rows[i].SeasonNum != rows[j].SeasonNum {
			return rows[i].SeasonNum < rows[j].SeasonNum
		}
		if rows[i].EpisodeNum != rows[j].EpisodeNum {
			return rows[i].EpisodeNum < rows[j].EpisodeNum
		}
		if rows[i].EpisodeFraction != rows[j].EpisodeFraction {
			return rows[i].EpisodeFraction < rows[j].EpisodeFraction
		}
		return rows[i].CreatedAt.Before(rows[j].CreatedAt)
	})
	// 先折叠同集的多个版本再统计总数与分页，与 payloadsForMedia 内部保持同一步骤。
	// 若按未折叠的行数报 TotalRecordCount（例如 S01E11 与 S01E11.5 两行折叠成一条），
	// 客户端会认为还有一条没取到，反复请求下一页 —— 分集列表就会一直加载不出来。
	rows = e.collapseMediaVersionRows(ctx, rows)
	total := len(rows)
	items, err := e.payloadsForMedia(ctx, pageSlice(rows, p.StartIndex, p.Limit), p.UserID)
	if err != nil {
		return nil, err
	}
	return map[string]any{"Items": items, "TotalRecordCount": total, "StartIndex": p.StartIndex}, nil
}

func (e *EmbyService) payloadsForMedia(ctx context.Context, rows []model.Media, userID string) ([]map[string]any, error) {
	// 请求级缓存：库类型与 series 标题整页只查一次，消除逐条目 N+1。
	ctx = e.withPayloadCache(ctx)
	e.prefetchPayloadCache(ctx, rows)
	rows = e.collapseMediaVersionRows(ctx, rows)
	userFavs := map[string]bool{}
	userPos := map[string]int64{}
	if userID != "" && len(rows) > 0 {
		mediaIDs := make([]string, 0, len(rows))
		for _, row := range rows {
			if strings.TrimSpace(row.ID) != "" {
				mediaIDs = append(mediaIDs, row.ID)
			}
		}
		if len(mediaIDs) == 0 {
			mediaIDs = []string{"__none__"}
		}
		var favs []model.Favorite
		favQuery := e.repo.DB.WithContext(ctx).Where("user_id = ?", userID).Where("media_id IN ?", mediaIDs)
		_ = favQuery.Find(&favs).Error
		for _, f := range favs {
			userFavs[f.MediaID] = true
		}
		var hist []model.PlaybackHistory
		histQuery := e.repo.DB.WithContext(ctx).Where("user_id = ?", userID).Where("media_id IN ?", mediaIDs)
		_ = histQuery.Find(&hist).Error
		for _, h := range hist {
			userPos[h.MediaID] = h.PositionMs
		}
	}

	items := make([]map[string]any, 0, len(rows))
	for _, m := range rows {
		items = append(items, e.itemPayload(ctx, &m, userFavs[m.ID], userPos[m.ID], false))
	}
	return items, nil
}

func (e *EmbyService) shouldCollapseMediaVersions(ctx context.Context, p ItemsParams) bool {
	if containsItemType(p.IncludeItemTypes, "Series") || containsItemType(p.IncludeItemTypes, "Season") {
		return false
	}
	if containsItemType(p.IncludeItemTypes, "Episode") && !containsItemType(p.IncludeItemTypes, "Movie") {
		return true
	}
	if p.ParentID == "" {
		return true
	}
	episodic, err := e.libraryIsEpisodic(ctx, p.ParentID)
	return err == nil && !episodic
}

func (e *EmbyService) collapseMediaVersionRows(ctx context.Context, rows []model.Media) []model.Media {
	if len(rows) < 2 {
		return rows
	}
	out := make([]model.Media, 0, len(rows))
	indexByKey := make(map[string]int, len(rows))
	for i := range rows {
		e.mergeCollapsedMediaRow(ctx, &out, indexByKey, &rows[i])
	}
	return out
}

// mergeCollapsedMediaRow 把一行并入折叠结果：同一版本键只留一张卡，遇到更好
// 的版本就地替换（位置不变，顺序仍是首次出现的顺序）。整页折叠与分批补取
// 共用这一步，保证两条路径对「哪些行算同一张卡」给出完全一致的答案。
func (e *EmbyService) mergeCollapsedMediaRow(ctx context.Context, cards *[]model.Media, indexByKey map[string]int, row *model.Media) {
	key := e.mediaVersionKey(ctx, row)
	if key == "" {
		*cards = append(*cards, *row)
		return
	}
	if idx, ok := indexByKey[key]; ok {
		if preferMediaVersion(*row, (*cards)[idx]) {
			(*cards)[idx] = *row
		}
		return
	}
	indexByKey[key] = len(*cards)
	*cards = append(*cards, *row)
}

// collapseMediaVersionPage 从排序头部开始分批取行并就地折叠，直到凑满
// start+limit 张卡片为止；返回折叠后的完整顺序列表（由调用方切片）以及
// 「符合条件的行是否已经取到底」。
//
// 折叠率取决于数据本身（同一部片有几个版本），固定倍数猜窗口必然在深翻时
// 失效。这里按批推进、批大小指数放大，硬上限是 rawTotal（未折叠的行数），
// 所以最深的一页最多也就是把结果扫一遍，不会退化成无上限的全表读取。
func (e *EmbyService) collapseMediaVersionPage(ctx context.Context, q *gorm.DB, order string, start, limit, rawTotal int) ([]model.Media, bool, error) {
	if rawTotal <= 0 {
		return nil, true, nil
	}
	need := start + limit
	if limit <= 0 {
		// limit<=0 表示整列都要，上限就是未折叠的行数。
		need = rawTotal
	}
	if need < 0 {
		need = 0
	}
	capacity := minInt(need, rawTotal)
	batch := maxInt(need*2, maxInt(limit, 200))
	if batch > rawTotal {
		batch = rawTotal
	}
	cards := make([]model.Media, 0, capacity)
	indexByKey := make(map[string]int, capacity)
	fetched := 0
	for {
		var rows []model.Media
		if err := q.Session(&gorm.Session{}).Order(order).Offset(fetched).Limit(batch).Find(&rows).Error; err != nil {
			return nil, false, err
		}
		for i := range rows {
			e.mergeCollapsedMediaRow(ctx, &cards, indexByKey, &rows[i])
		}
		fetched += len(rows)
		if len(rows) < batch || fetched >= rawTotal {
			return cards, true, nil
		}
		if len(cards) >= need {
			return cards, false, nil
		}
		// 还不够本页：窗口翻倍再取，但不超过剩余行数。
		batch *= 2
		if rest := rawTotal - fetched; batch > rest {
			batch = rest
		}
	}
}

// collapsedMediaVersionCount 数折叠后的卡片数。折叠键由 mediaVersionKey 在
// Go 侧算（含库合并、特典目录判定），SQL 里没法 GROUP BY 出来，所以只取组键
// 用得上的列分批扫一遍，不把整行读进内存。
func (e *EmbyService) collapsedMediaVersionCount(ctx context.Context, q *gorm.DB, order string) (int, error) {
	const batchSize = 1000
	keys := make(map[string]struct{}, batchSize)
	fetched := 0
	for {
		var rows []model.Media
		err := q.Session(&gorm.Session{}).
			Select("media.id, media.library_id, media.title, media.original_name, media.year, media.season_num, media.episode_num, media.episode_fraction, media.path, media.tm_db_id, media.bangumi_id").
			Order(order).
			Offset(fetched).
			Limit(batchSize).
			Find(&rows).Error
		if err != nil {
			return 0, err
		}
		for i := range rows {
			key := e.mediaVersionKey(ctx, &rows[i])
			if key == "" {
				// 没有折叠键的行各自算一张卡，与 mergeCollapsedMediaRow 一致。
				key = fmt.Sprintf("\x00row:%d", fetched+i)
			}
			keys[key] = struct{}{}
		}
		fetched += len(rows)
		if len(rows) < batchSize {
			return len(keys), nil
		}
	}
}

func (e *EmbyService) seriesItemsForLibrary(ctx context.Context, libraryID string, p ItemsParams) (map[string]any, error) {
	cacheKey := e.embyItemsCacheKey("series-items-v1", p)
	var cached embyItemsCacheValue
	if e.cache != nil && e.cache.GetJSON(ctx, cacheKey, &cached) {
		e.rememberArtworkRefs(cached.Artwork)
		return map[string]any{
			"Items":            cached.Items,
			"TotalRecordCount": int(cached.TotalRecordCount),
			"StartIndex":       cached.StartIndex,
		}, nil
	}

	q := embyPrimaryMediaOnly(e.repo.DB.WithContext(ctx).Model(&model.Media{}).Where("season_num > 0 OR episode_num > 0"))
	q = e.applyUserMediaVisibility(ctx, q, p.UserID)
	if libraryID != "" {
		q = q.Where("library_id IN ?", e.mergedLibraryIDs(ctx, libraryID))
	}
	if p.SearchTerm != "" {
		// ILIKE（PostgreSQL）/ LIKE（SQLite）由方言决定，避免换库后搜索词
		// 大小写不匹配就搜不到结果。
		likeOp := repository.LikeOperator(e.repo.DB)
		term := "%" + p.SearchTerm + "%"
		q = q.Where("title "+likeOp+" ? OR original_name "+likeOp+" ?", term, term)
	}
	if containsEmbyFilter(p.Filters, "IsFavorite") {
		if strings.TrimSpace(p.UserID) == "" {
			return map[string]any{"Items": []map[string]any{}, "TotalRecordCount": 0, "StartIndex": p.StartIndex}, nil
		}
		q = q.Joins("JOIN favorites ON favorites.media_id = media.id AND favorites.user_id = ? AND favorites.deleted_at IS NULL", p.UserID)
	}
	var rows []model.Media
	if err := q.Order(mediaReleaseOrderSQL(true)).Limit(embySeriesGroupingLimit).Find(&rows).Error; err != nil {
		return nil, err
	}
	groups := e.seriesGroupsFromMedia(ctx, rows)
	sortSeriesGroups(groups, p)
	total := len(groups)
	pageGroups := pageSlice(groups, p.StartIndex, p.Limit)
	items := make([]map[string]any, 0, len(pageGroups))
	for _, group := range pageGroups {
		items = append(items, e.seriesPayload(group))
	}
	out := map[string]any{"Items": items, "TotalRecordCount": total, "StartIndex": p.StartIndex}
	if e.cache != nil {
		e.cache.SetJSON(ctx, cacheKey, embyItemsCacheValue{
			Items:            items,
			TotalRecordCount: int64(total),
			StartIndex:       p.StartIndex,
			Artwork:          e.artworkRefsForSeriesGroups(pageGroups),
		}, time.Duration(e.mediaCacheTTLSeconds())*time.Second)
	}
	return out, nil
}
