package service

import (
	"context"
	"crypto/sha1"
	"encoding/hex"
	"fmt"
	"gorm.io/gorm"
	"sort"
	"strings"
	"time"

	"github.com/truewhile/MeBox/internal/model"
	"github.com/truewhile/MeBox/internal/repository"
)

type mediaListCacheValue struct {
	Items []model.Media `json:"items"`
	Total int64         `json:"total"`
}

func (s *MediaService) mediaListCacheKey(libraryID string, libraryIDs []string, page, pageSize int, filter repository.MediaQueryFilter) string {
	allowed := append([]string(nil), filter.AllowedLibraryIDs...)
	hidden := append([]string(nil), filter.HiddenLibraryIDs...)
	libs := append([]string(nil), libraryIDs...)
	sort.Strings(allowed)
	sort.Strings(hidden)
	sort.Strings(libs)
	sum := sha1.Sum([]byte(strings.Join([]string{
		libraryID,
		strings.Join(libs, ","),
		fmt.Sprintf("%d:%d:%t", page, pageSize, filter.IncludeNSFW),
		strings.Join(allowed, ","),
		strings.Join(hidden, ","),
		filter.SeriesID,
		filterFingerprint(filter),
	}, "|")))
	return "media:list:" + hex.EncodeToString(sum[:])
}

// filterFingerprint 把影响结果的筛选维度序列化成稳定字符串。
//
// 缓存键必须覆盖所有会改变结果的过滤条件：漏一个就会出现「先打开未筛选列表，
// 再筛选时命中旧缓存」这类脏读（返回不带筛选的数据）。新增过滤字段时只改这里。
func filterFingerprint(filter repository.MediaQueryFilter) string {
	genres := append([]string(nil), filter.Genres...)
	sort.Strings(genres)
	return strings.Join([]string{
		"genres=" + strings.Join(genres, ","),
		fmt.Sprintf("year=%d-%d", filter.YearMin, filter.YearMax),
		fmt.Sprintf("rating=%.2f", filter.RatingMin),
		fmt.Sprintf("unwatched=%t:%s", filter.UnwatchedOnly, filter.UnwatchedUserID),
		fmt.Sprintf("primary=%t", filter.PrimaryOnly),
	}, "&")
}

func (s *MediaService) libraryPreviewCacheKey(libraries []model.Library, cardLimit int, filter repository.MediaQueryFilter, includeCounts bool) string {
	libIDs := make([]string, len(libraries))
	for i, lib := range libraries {
		libIDs[i] = lib.ID
	}
	sort.Strings(libIDs)
	allowed := append([]string(nil), filter.AllowedLibraryIDs...)
	hidden := append([]string(nil), filter.HiddenLibraryIDs...)
	sort.Strings(allowed)
	sort.Strings(hidden)
	sum := sha1.Sum([]byte(strings.Join([]string{
		"preview",
		strings.Join(libIDs, ","),
		fmt.Sprintf("%d:%t:%t", cardLimit, filter.IncludeNSFW, includeCounts),
		strings.Join(allowed, ","),
		strings.Join(hidden, ","),
		filter.SeriesID,
	}, "|")))
	return "media:preview:" + hex.EncodeToString(sum[:])
}

func (s *MediaService) seriesCardsCacheKey(libraryID string, visibility MediaVisibility) string {
	allowed := append([]string(nil), visibility.AllowedLibraryIDs...)
	hidden := append([]string(nil), visibility.HiddenLibraryIDs...)
	sort.Strings(allowed)
	sort.Strings(hidden)
	sum := sha1.Sum([]byte(strings.Join([]string{
		libraryID,
		fmt.Sprintf("%t", visibility.IncludeNSFW),
		strings.Join(allowed, ","),
		strings.Join(hidden, ","),
	}, "|")))
	return "media:series-cards:" + hex.EncodeToString(sum[:])
}

func (s *MediaService) libraryCountCacheKey(libraryIDs []string, filter repository.MediaQueryFilter) string {
	ids := append([]string(nil), libraryIDs...)
	allowed := append([]string(nil), filter.AllowedLibraryIDs...)
	hidden := append([]string(nil), filter.HiddenLibraryIDs...)
	sort.Strings(ids)
	sort.Strings(allowed)
	sort.Strings(hidden)
	sum := sha1.Sum([]byte(strings.Join([]string{
		"counts",
		strings.Join(ids, ","),
		fmt.Sprintf("%t", filter.IncludeNSFW),
		strings.Join(allowed, ","),
		strings.Join(hidden, ","),
		filter.SeriesID,
	}, "|")))
	return "media:lib-counts:" + hex.EncodeToString(sum[:])
}

func (s *MediaService) mediaCacheTTLSeconds() int {
	if s == nil || s.cfg == nil || s.cfg.Cache.MediaTTLSeconds < 1 {
		return 90
	}
	return s.cfg.Cache.MediaTTLSeconds
}

// mediaObjectTTL 对象缓存与字节缓存同 TTL，失效同走 invalidateMediaCache
// 的 DeletePrefix("media:")（对象存储一并清除）。
func (s *MediaService) mediaObjectTTL() time.Duration {
	return time.Duration(s.mediaCacheTTLSeconds()) * time.Second
}

// derivedReadCacheTTL 给首页预览、剧集分组、库计数这类派生读缓存一个更长的
// 下限。扫描/刮削/删改都会走 invalidateMediaCache 清掉 media: 前缀，所以
// 拉长 TTL 不会在写入后继续吐旧卡片。配置里的 TTL 更长时仍以配置为准。
func (s *MediaService) derivedReadCacheTTL() time.Duration {
	ttl := s.mediaObjectTTL()
	const floor = 10 * time.Minute
	if ttl < floor {
		return floor
	}
	return ttl
}

func hashObjectCacheKey(parts []string) string {
	sum := sha1.Sum([]byte(strings.Join(parts, "|")))
	return hex.EncodeToString(sum[:])
}

// groupedItemsCacheKey caches the fully grouped version list. Version grouping
// requires scanning every row in the library, so recomputing it for each page
// request makes pagination O(pages × library size) instead of O(library size).
// Only the grouped result is cached; caching the ungrouped rows as well would
// duplicate large libraries in the process memory for no additional hit path.
func (s *MediaService) groupedItemsCacheKey(libraryID string, libraryIDs []string, filter repository.MediaQueryFilter) string {
	libs := append([]string(nil), libraryIDs...)
	sort.Strings(libs)
	allowed := append([]string(nil), filter.AllowedLibraryIDs...)
	hidden := append([]string(nil), filter.HiddenLibraryIDs...)
	sort.Strings(allowed)
	sort.Strings(hidden)
	return "media:obj:grouped-items:" + hashObjectCacheKey([]string{
		libraryID,
		strings.Join(libs, ","),
		fmt.Sprintf("%t", filter.IncludeNSFW),
		strings.Join(allowed, ","),
		strings.Join(hidden, ","),
		filter.SeriesID,
		filterFingerprint(filter),
	})
}

// libraryRowsCacheKey 整库可见行 + 预计算剧集索引的对象缓存（剧集卡片/剧集
// 列表共用一次 SQL 加载与一次 key 解析）。
func (s *MediaService) libraryRowsCacheKey(libraryID string, visibility MediaVisibility) string {
	allowed := append([]string(nil), visibility.AllowedLibraryIDs...)
	hidden := append([]string(nil), visibility.HiddenLibraryIDs...)
	sort.Strings(allowed)
	sort.Strings(hidden)
	return "media:obj:library-rows:" + hashObjectCacheKey([]string{
		libraryID,
		fmt.Sprintf("%t", visibility.IncludeNSFW),
		strings.Join(allowed, ","),
		strings.Join(hidden, ","),
	})
}

// libraryCardsObjectKey 系列卡片结果的对象缓存（与 seriesCardsCacheKey 同维度，
// 换独立前缀避免与字节缓存 key 冲突）。
func (s *MediaService) libraryCardsObjectKey(libraryID string, visibility MediaVisibility) string {
	return s.seriesCardsCacheKey(libraryID, visibility) + ":obj"
}

// 版本分组对象的缓存 key。
//
// 详情页的「同片多版本」以前每次都现算：条目没有 series_id / tmdb / douban /
// thetvdb 时走不到收窄分支，会直接把这个库最多 5000 行整行读出来再逐条算版本
// 键（实测 5000 行的库单次 ~180ms，且没有缓存）。同一个版本组的结果只随扫描/
// 刮削变化，所以按「合并库集合 + 版本组键」缓存，配合 media: 前缀一起被
// invalidateMediaCache 清掉。
func (s *MediaService) versionSiblingsCacheKey(libraryIDs []string, groupKey string) string {
	libs := append([]string(nil), libraryIDs...)
	sort.Strings(libs)
	return "media:obj:version-siblings:" + hashObjectCacheKey([]string{
		strings.Join(libs, ","),
		groupKey,
	})
}

func (s *MediaService) invalidateMediaCache(ctx context.Context) {
	// 折叠顺序表是独立的进程内缓存，库有变动时必须一起丢弃，否则新片
	// 要等 2 分钟 TTL 才会出现。
	var db *gorm.DB
	if s != nil && s.repo != nil {
		db = s.repo.DB
	}
	// 内存立即失效；数据库副本按 3 秒去抖清理（见 scheduleCollapseIndexPurge）。
	invalidateCollapseIndex(db)
	if s != nil && s.cache != nil {
		s.cache.DeletePrefix(ctx, "media:")
		s.cache.DeletePrefix(ctx, "stats:")
	}
}
