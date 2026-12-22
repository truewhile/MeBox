package service

func (e *EmbyService) seriesPayload(group embySeriesGroup) map[string]any {
	e.rememberSeriesGroup(group)
	imageTags := map[string]string{}
	backdropTags := []string{}
	// 整部剧的主图可能就是剧根的竖版 poster.jpg，tag 要跟着那张图走：
	// 本地文件时是内容指纹，换图客户端才会重拉。
	primaryTag := seriesArtworkTag(group)
	if group.PosterURL != "" && primaryTag != "" {
		imageTags["Primary"] = primaryTag
	}
	if group.BackdropURL != "" || group.PosterURL != "" {
		backdropTags = append(backdropTags, embyVirtualImageTag(group.ID, embyVirtualBackdropTagSuffix))
	}
	lastMediaAdded := group.DateLastMediaAdded
	if lastMediaAdded.IsZero() {
		lastMediaAdded = group.CreatedAt
	}
	item := map[string]any{
		"Id":                 group.ID,
		"Name":               group.Name,
		"ServerId":           embyServerID,
		"Type":               "Series",
		"MediaType":          "Video",
		"IsFolder":           true,
		"ParentId":           group.LibraryID,
		"ProductionYear":     group.Year,
		"Overview":           group.Overview,
		"CommunityRating":    group.Rating,
		"RecursiveItemCount": len(group.Episodes),
		"ChildCount":         len(e.seasonsForSeries(group)),
		"DateCreated":        group.CreatedAt,
		"DateLastMediaAdded": lastMediaAdded,
		"ImageTags":          imageTags,
		"BackdropImageTags":  backdropTags,
		"People":             []map[string]any{},
		"ProviderIds": map[string]string{
			"Tmdb":    intToStr(group.TMDbID),
			"Bangumi": intToStr(group.BangumiID),
		},
		"UserData": emptyUserData(),
	}
	if group.PosterURL != "" && primaryTag != "" {
		item["PrimaryImageTag"] = primaryTag
	}
	if premiered, ok := embyPremiereDate(group.ReleaseDate); ok {
		item["PremiereDate"] = premiered
	}
	return item
}

func (e *EmbyService) seasonPayload(season embySeasonGroup) map[string]any {
	e.rememberSeasonGroup(season)
	imageTags := map[string]string{}
	backdropTags := []string{}
	// 季的主图与所属剧共用同一张海报，tag 也跟着那张图（本地文件时是内容指纹）。
	primaryTag := seasonArtworkTag(season)
	seriesTag := seasonSeriesArtworkTag(season)
	if season.Series.PosterURL != "" && primaryTag != "" {
		imageTags["Primary"] = primaryTag
	}
	if season.Series.BackdropURL != "" || season.Series.PosterURL != "" {
		backdropTags = append(backdropTags, embyVirtualImageTag(season.ID, embyVirtualBackdropTagSuffix))
	}
	item := map[string]any{
		"Id":                season.ID,
		"Name":              season.Name,
		"ServerId":          embyServerID,
		"Type":              "Season",
		"MediaType":         "Video",
		"IsFolder":          true,
		"ParentId":          season.SeriesID,
		"SeriesId":          season.SeriesID,
		"SeriesName":        season.Series.Name,
		"IndexNumber":       season.SeasonNum,
		"ChildCount":        len(season.Episodes),
		"ImageTags":         imageTags,
		"BackdropImageTags": backdropTags,
		"People":            []map[string]any{},
		"UserData":          emptyUserData(),
	}
	if season.Series.PosterURL != "" && primaryTag != "" {
		item["PrimaryImageTag"] = primaryTag
		if seriesTag != "" {
			item["SeriesPrimaryImageTag"] = seriesTag
		}
	}
	if season.Series.BackdropURL != "" || season.Series.PosterURL != "" {
		item["ParentBackdropItemId"] = season.Series.ID
		item["ParentBackdropImageTags"] = []string{embyVirtualImageTag(season.Series.ID, embyVirtualBackdropTagSuffix)}
	}
	return item
}
