package service

// Match describes a successful metadata match. The same struct is reused
// across providers; provider-specific IDs sit side-by-side so the scraper
// orchestrator can write them all into a single update.
type Match struct {
	Provider      string           `json:"provider,omitempty"`
	TMDbID        int              `json:"tmdb_id"`
	BangumiID     int              `json:"bangumi_id"`
	DoubanID      string           `json:"douban_id,omitempty"`
	TheTVDBID     string           `json:"thetvdb_id,omitempty"`
	MediaType     string           `json:"media_type,omitempty"`
	Title         string           `json:"title"`
	OriginalName  string           `json:"original_name,omitempty"`
	Overview      string           `json:"overview"`
	PosterURL     string           `json:"poster_url"`
	BackdropURL   string           `json:"backdrop_url"`
	Year          int              `json:"year"`
	ReleaseDate   string           `json:"release_date,omitempty"`
	Rating        float32          `json:"rating"`
	Languages     []string         `json:"languages,omitempty"`
	Countries     []string         `json:"countries,omitempty"`
	Genres        []string         `json:"genres,omitempty"`
	Aliases       []string         `json:"aliases,omitempty"`
	People        []map[string]any `json:"-"`
	NSFW          bool             `json:"nsfw,omitempty"`
	SearchKeyword string           `json:"-"`
}

// TMDbEpisodeDetails holds per-episode metadata from /tv/{id}/season/{season}/episode/{episode}.
type TMDbEpisodeDetails struct {
	Name     string
	Overview string
	StillURL string
	AirYear  int
	Rating   float32
	Runtime  int
}

// TMDbDetails holds extended metadata from the /movie/{id} or /tv/{id} endpoints.
type TMDbDetails struct {
	Languages []string `json:"languages"`
	Countries []string `json:"countries"`
	Genres    []string `json:"genres"`

	// Title / OriginalName 来自同一次 /movie/{id} 或 /tv/{id} 响应（movie 用
	// title / original_title，tv 用 name / original_name），不额外发请求。
	// 演职员采集用它们和文件名比对，判断这次 tm_db_id 的匹配是否可信——
	// media.title / year 可能已被上一次错匹配改写，不能拿来自证。
	Title        string `json:"-"`
	OriginalName string `json:"-"`

	// Credits 是 append_to_response=credits,aggregate_credits 带回的演职员表。
	// movie 走 credits，tv 优先用 aggregate_credits（角色/职务在 roles[]/jobs[]
	// 里）；两者都为空时为 nil。
	Credits *TMDbCredits `json:"-"`
}
