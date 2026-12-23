package service

import (
	"crypto/sha256"
	"encoding/hex"
	"sort"
	"strconv"
	"strings"
	"time"
)

type embyItemsCacheValue struct {
	Items            []map[string]any          `json:"items"`
	TotalRecordCount int64                     `json:"total_record_count"`
	StartIndex       int                       `json:"start_index"`
	Artwork          map[string]embyArtworkRef `json:"artwork,omitempty"`
}

type embyLatestCacheValue struct {
	Items   []map[string]any          `json:"items"`
	Artwork map[string]embyArtworkRef `json:"artwork,omitempty"`
}

type embyCountsCacheValue struct {
	MovieCount   int64 `json:"movie_count"`
	SeriesCount  int64 `json:"series_count"`
	EpisodeCount int64 `json:"episode_count"`
	ItemCount    int64 `json:"item_count"`
}

func (e *EmbyService) embyItemsCacheKey(kind string, p ItemsParams) string {
	includeTypes := append([]string(nil), p.IncludeItemTypes...)
	filters := append([]string(nil), p.Filters...)
	ids := append([]string(nil), p.IDs...)
	sort.Strings(includeTypes)
	sort.Strings(filters)
	sort.Strings(ids)
	sum := sha256.Sum256([]byte(strings.Join([]string{
		kind,
		p.UserID,
		p.ParentID,
		strings.Join(ids, ","),
		p.SearchTerm,
		strings.Join(includeTypes, ","),
		strings.Join(filters, ","),
		strconv.FormatBool(p.Recursive),
		p.SortBy,
		p.SortOrder,
		strconv.Itoa(p.StartIndex),
		strconv.Itoa(p.Limit),
		formatSeasonIndexCacheKeyPart(p.SeasonIndex),
		// Fields 决定列表是否生成 MediaSources（重字段）。同一组其余参数下，
		// 「点名要」与「没点名」是两种不同响应体，必须分开缓存，否则会互相污染：
		// 先来的全量响应会把后来的精简响应挤掉，反之则让客户端拿不到片源。
		strconv.FormatBool(embyWantsMediaSources(p.Fields)),
	}, "|")))
	return "media:emby:" + hex.EncodeToString(sum[:])
}

// embyItemsScopeKey 归一化「会影响结果集内容」的维度，供跨分页共享的缓存使用
// （典型是折叠顺序表）。与 embyItemsCacheKey 的唯一区别是刻意不含
// StartIndex / Limit：同一次浏览的每一页只有这两个参数不同，其余维度
// 一旦不同就是另一个结果集，绝不能共用同一份缓存。
//
// extra 用来补充调用方特有条件（例如已经算好的 ORDER BY 串）。
func embyItemsScopeKey(kind string, p ItemsParams, extra ...string) string {
	includeTypes := append([]string(nil), p.IncludeItemTypes...)
	filters := append([]string(nil), p.Filters...)
	ids := append([]string(nil), p.IDs...)
	sort.Strings(includeTypes)
	sort.Strings(filters)
	sort.Strings(ids)
	parts := []string{
		kind,
		p.UserID,
		p.ParentID,
		strings.Join(ids, ","),
		p.SearchTerm,
		strings.Join(includeTypes, ","),
		strings.Join(filters, ","),
		strconv.FormatBool(p.Recursive),
		p.SortBy,
		p.SortOrder,
		formatSeasonIndexCacheKeyPart(p.SeasonIndex),
	}
	parts = append(parts, extra...)
	// 每段带长度前缀：否则 SearchTerm="a|b" 与「SearchTerm=a + 另一个维度=b」
	// 会拼出同一串，产生 key 撞车（缓存串味）。
	framed := make([]string, 0, len(parts))
	for _, part := range parts {
		framed = append(framed, strconv.Itoa(len(part))+":"+part)
	}
	sum := sha256.Sum256([]byte(strings.Join(framed, "|")))
	return hex.EncodeToString(sum[:])
}

// formatSeasonIndexCacheKeyPart keeps "no season filter" distinct from "season 0"
// so a client's Season=0 (specials) request never reuses an unfiltered response.
func formatSeasonIndexCacheKeyPart(seasonIndex *int) string {
	if seasonIndex == nil {
		return "season:*"
	}
	return "season:" + strconv.Itoa(*seasonIndex)
}

func (e *EmbyService) embyLatestCacheKey(userID, parentID string, limit int) string {
	// v2: payload tags for virtual artwork changed so clients drop cached placeholders.
	sum := sha256.Sum256([]byte(strings.Join([]string{"latest-v2", userID, parentID, strconv.Itoa(limit)}, "|")))
	return "media:emby:" + hex.EncodeToString(sum[:])
}

// embySimilarCacheKey 是「相似推荐」结果的缓存键。
//
// userID 必须参与键名：候选集的可见性（AllowedLibraryIDs、NSFW）由用户决定，
// 混用会把别的用户可见的条目推荐给当前用户。limit 同理影响结果条数与排序。
func (e *EmbyService) embySimilarCacheKey(mediaID, userID string, limit int) string {
	sum := sha256.Sum256([]byte(strings.Join([]string{"similar-v1", mediaID, userID, strconv.Itoa(limit)}, "|")))
	return "media:emby:" + hex.EncodeToString(sum[:])
}

// defaultEmbyLatestCacheTTLSeconds 是 Emby「最新添加」缓存的兜底时长。
const defaultEmbyLatestCacheTTLSeconds = 900

// embyLatestStaleWindow 是「最新添加」载荷在进程内保留的陈旧副本时长。
//
// 客户端空闲很久之后再打开首页时，新鲜期早已过去：生产环境观察到这时
// 73 个媒体库的 Latest 同时回源，首批请求要 8-25s 才回来，客户端等不及
// 还会重试，进一步放大压力。保留陈旧副本后，这类请求立刻拿到上次的结果，
// 由后台异步重建（见 refreshLatestItemsAsync），用户不再等 SQL。
const embyLatestStaleWindow = 24 * time.Hour

// embyLatestCacheTTLSeconds 返回「最新添加」列表的缓存时长。它刻意比通用
// 媒体缓存更长：客户端刷新首页时会同时请求全部媒体库的 Latest（生产环境
// 观察到 73 个并发），缓存一旦集中过期，这批请求会同时穿透并各自重建
// payload。延长后稳态下几乎全部命中缓存，冷启动频率也随之下降。
func (e *EmbyService) embyLatestCacheTTLSeconds() int {
	if e == nil || e.cfg == nil || e.cfg.Cache.EmbyLatestTTLSeconds < 1 {
		return defaultEmbyLatestCacheTTLSeconds
	}
	return e.cfg.Cache.EmbyLatestTTLSeconds
}

func (e *EmbyService) mediaCacheTTLSeconds() int {
	if e == nil || e.cfg == nil || e.cfg.Cache.MediaTTLSeconds < 1 {
		return 90
	}
	return e.cfg.Cache.MediaTTLSeconds
}
