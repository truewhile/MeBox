package service

type ScrapeOptions struct {
	RetryNoMatch        bool
	IncludeMatched      bool
	RefreshWeakMatched  bool
	EpisodeArtwork      *bool
	DeferEpisodeDetails bool
	ForceRematch        bool
	RebuildIdentity     bool
	// MatchQuery 是触发本次匹配的搜索词（自动刮削里就是候选标题）。
	// tm_db_id 写入守卫拿它判断标题可信度（scraper_tmdb_write_guard.go）；
	// 手动匹配不填，守卫回落到 media 的 original_name / title。
	MatchQuery     string
	resultProvider *string
}

func (o ScrapeOptions) episodeArtworkEnabled() bool {
	return o.EpisodeArtwork == nil || *o.EpisodeArtwork
}

func skipEpisodeArtworkOptions(retryNoMatch bool) ScrapeOptions {
	episodeArtwork := false
	return ScrapeOptions{RetryNoMatch: retryNoMatch, EpisodeArtwork: &episodeArtwork}
}

func (o ScrapeOptions) recordProvider(provider string) {
	if o.resultProvider != nil {
		*o.resultProvider = provider
	}
}
