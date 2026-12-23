package service

import (
	"context"
	"sort"
	"strings"
	"time"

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
	var total int64
	var rows []model.Media
	if collapseVersions {
		// 折叠结果按「卡片顺序表」缓存，key 不含 StartIndex / Limit：
		// 同一库、同一排序下所有分页共享同一份顺序表，翻页只做切片，
		// 不再每页重扫全库。某 4201 行的库（3127 张卡）实测：
		// 每页现算约 1.5 秒 → 命中缓存后为个位数毫秒。
		// 可见性指纹进 key：NSFW 开关 / 允许库一变，旧顺序表立即失效。
		// mediaVisibility 自带 30 秒缓存，这里不额外打库。
		visKey := mediaVisibilityScopeKey(e.mediaVisibility(ctx, p.UserID))
		indexKey := e.collapseIndexKey(p, order, visKey)
		// 命中时不必 Count：total 只在「构建顺序表」时当 rawTotal 用，
		// 命中后立刻被 len(ids) 覆盖，白跑一次全库计数（实测每页 1–5 ms）。
		ids, hit := e.loadCollapseIndexCached(ctx, indexKey)
		if !hit {
			if err := q.Count(&total).Error; err != nil {
				return nil, err
			}
			built, err := e.collapseIndexFor(ctx, q, order, int(total), indexKey, p.ParentID)
			if err != nil {
				return nil, err
			}
			ids = built
		}
		total = int64(len(ids))
		start := p.StartIndex
		if start < 0 {
			start = 0
		}
		if start > len(ids) {
			start = len(ids)
		}
		end := start + p.Limit
		if p.Limit <= 0 || end > len(ids) {
			end = len(ids)
		}
		var err error
		rows, err = e.mediaByIDsInOrder(ctx, ids[start:end])
		if err != nil {
			return nil, err
		}
	} else {
		if err := q.Count(&total).Error; err != nil {
			return nil, err
		}
		if err := q.Order(order).Offset(p.StartIndex).Limit(p.Limit).Find(&rows).Error; err != nil {
			return nil, err
		}
	}
	// 走顺序表分支时 rows 已经是折叠后的代表行，再折叠一遍是纯浪费。
	items, err := e.payloadsForMediaRows(ctx, rows, p.UserID, embyWantsMediaSources(p.Fields), collapseVersions)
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
	items, err := e.payloadsForMedia(ctx, pageSlice(rows, p.StartIndex, p.Limit), p.UserID, embyWantsMediaSources(p.Fields))
	if err != nil {
		return nil, err
	}
	return map[string]any{"Items": items, "TotalRecordCount": total, "StartIndex": p.StartIndex}, nil
}

func (e *EmbyService) payloadsForMedia(ctx context.Context, rows []model.Media, userID string, includeMediaSources bool) ([]map[string]any, error) {
	return e.payloadsForMediaRows(ctx, rows, userID, includeMediaSources, false)
}

// payloadsForMediaRows 是 payloadsForMedia 的实现。alreadyCollapsed 为 true 时
// 跳过内部折叠：入参已按同一份顺序表取回，组内早就是每键一行，
// 再折叠一遍只是重复算 mediaVersionKey（每页 20 次、每次十余条正则）。
func (e *EmbyService) payloadsForMediaRows(ctx context.Context, rows []model.Media, userID string, includeMediaSources, alreadyCollapsed bool) ([]map[string]any, error) {
	// 请求级缓存：库类型与 series 标题整页只查一次，消除逐条目 N+1。
	ctx = e.withPayloadCache(ctx)
	e.prefetchPayloadCache(ctx, rows)
	if !alreadyCollapsed {
		rows = e.collapseMediaVersionRows(ctx, rows)
	}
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
		items = append(items, e.itemPayload(ctx, &m, userFavs[m.ID], userPos[m.ID], false, includeMediaSources))
	}
	return items, nil
}

func (e *EmbyService) shouldCollapseMediaVersions(ctx context.Context, p ItemsParams) bool {
	// 只有「纯系列/季」请求才不折叠。
	//
	// 折叠只作用于 media 行，Series/Season 由别的分支处理，不会混进这里。
	// 原先只要参数里出现 Series 就直接返回 false，于是同一个库在
	// `IncludeItemTypes=Movie,Series,Audio,Video`（某 PC 客户端就是这样）的请求下
	// 退化成按行数分页：某 4201 行的库、每页 47 张要 490 ms；
	// 而 `IncludeItemTypes=Movie` 请求走折叠只要 6 ms。两者卡片口径也不一致。
	hasSeries := containsItemType(p.IncludeItemTypes, "Series")
	hasMovie := containsItemType(p.IncludeItemTypes, "Movie")
	if containsItemType(p.IncludeItemTypes, "Season") {
		return false
	}
	if hasSeries && !hasMovie {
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
