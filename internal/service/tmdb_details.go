package service

import (
	"context"
	"fmt"
	"net/url"
	"strings"

	"go.uber.org/zap"
)

// GetDetails fetches extended metadata for a TMDb ID.
//
// 一次请求同时取三类附加数据：
//   - append_to_response=genres   语言 / 国家 / 类型
//   - append_to_response=credits  演职员（movie 的主来源）
//   - append_to_response=aggregate_credits 剧集汇总演职员（tv 的主来源，
//     角色在 roles[]、职务在 jobs[] 里）
//
// 人员采集（PersonSyncService）复用同一个返回值，避免为同一部片发两次请求。
// mediaType should be "movie" or "tv".
func (t *TMDbProvider) GetDetails(ctx context.Context, tmdbID int, mediaType string) (*TMDbDetails, error) {
	apiKey := t.resolveAPIKey(ctx)
	if apiKey == "" {
		return nil, fmt.Errorf("tmdb: no API key available")
	}
	base := t.resolveBaseURL(ctx)

	path := "/movie/" + fmt.Sprint(tmdbID)
	if mediaType == "tv" {
		path = "/tv/" + fmt.Sprint(tmdbID)
	}

	q := url.Values{}
	q.Set("api_key", apiKey)
	q.Set("language", "zh-CN")
	q.Set("append_to_response", "genres,credits,aggregate_credits")
	u := base + path + "?" + q.Encode()

	// Response structs for /movie/{id} and /tv/{id}
	type genre struct {
		Name string `json:"name"`
	}
	type movieResult struct {
		OriginalLanguage    string `json:"original_language"`
		Title               string `json:"title"`
		OriginalTitle       string `json:"original_title"`
		ProductionCountries []struct {
			Iso3166_1 string `json:"iso_3166_1"`
		} `json:"production_countries"`
		SpokenLanguages []struct {
			Iso639_1 string `json:"iso_639_1"`
		} `json:"spoken_languages"`
		Genres           []genre     `json:"genres"`
		Credits          TMDbCredits `json:"credits"`
		AggregateCredits TMDbCredits `json:"aggregate_credits"`
	}
	type tvResult struct {
		Name            string   `json:"name"`
		OriginalName    string   `json:"original_name"`
		OriginCountry   []string `json:"origin_country"`
		SpokenLanguages []struct {
			Iso639_1 string `json:"iso_639_1"`
		} `json:"spoken_languages"`
		Genres           []genre     `json:"genres"`
		Credits          TMDbCredits `json:"credits"`
		AggregateCredits TMDbCredits `json:"aggregate_credits"`
	}

	var (
		languages    []string
		countries    []string
		genres       []string
		credits      *TMDbCredits
		title        string
		originalName string
	)

	if mediaType == "tv" {
		var r tvResult
		if err := t.getJSON(ctx, u, &r); err != nil {
			return nil, err
		}
		// Spoken languages
		for _, l := range r.SpokenLanguages {
			languages = append(languages, l.Iso639_1)
		}
		// Origin countries
		countries = append(countries, r.OriginCountry...)
		// Genres
		for _, g := range r.Genres {
			genres = append(genres, g.Name)
		}
		credits = preferAggregateCredits(r.Credits, r.AggregateCredits)
		title = strings.TrimSpace(r.Name)
		originalName = strings.TrimSpace(r.OriginalName)
	} else {
		var r movieResult
		if err := t.getJSON(ctx, u, &r); err != nil {
			return nil, err
		}
		// Original language
		if r.OriginalLanguage != "" {
			languages = append(languages, r.OriginalLanguage)
		}
		// Spoken languages
		for _, l := range r.SpokenLanguages {
			languages = append(languages, l.Iso639_1)
		}
		// Production countries
		for _, c := range r.ProductionCountries {
			countries = append(countries, c.Iso3166_1)
		}
		// Genres
		for _, g := range r.Genres {
			genres = append(genres, g.Name)
		}
		credits = preferAggregateCredits(r.Credits, r.AggregateCredits)
		title = strings.TrimSpace(r.Title)
		originalName = strings.TrimSpace(r.OriginalTitle)
	}

	// Deduplicate
	languages = deduplicate(languages)
	countries = deduplicate(countries)
	genres = deduplicate(genres)

	t.log.Debug("tmdb: getDetails",
		zap.Int("tmdb_id", tmdbID),
		zap.String("type", mediaType),
		zap.Strings("languages", languages),
		zap.Strings("countries", countries),
		zap.Strings("genres", genres),
	)

	return &TMDbDetails{
		Languages:    languages,
		Countries:    countries,
		Genres:       genres,
		Credits:      credits,
		Title:        title,
		OriginalName: originalName,
	}, nil
}

// preferAggregateCredits 选择要落库的演职员表。
//
// tv 的 aggregate_credits 覆盖整部剧（含全部季），比单季 credits 完整，优先用；
// movie 没有 aggregate_credits，返回的 credits 就是唯一来源。两者都空时返回 nil，
// 让调用方区分「没有数据」和「有数据但全被过滤」。
func preferAggregateCredits(credits, aggregate TMDbCredits) *TMDbCredits {
	if !aggregate.Empty() {
		return &aggregate
	}
	if !credits.Empty() {
		return &credits
	}
	return nil
}

// hasTMDbKey 报告当前是否有可用的 TMDb key（config 或数据库）。
// 采集层用它决定是否跳过请求：没配 key 是正常部署状态，不该报错。
func (t *TMDbProvider) hasTMDbKey(ctx context.Context) bool {
	if t == nil || t.cfg == nil {
		return false
	}
	return strings.TrimSpace(t.resolveAPIKey(ctx)) != ""
}
