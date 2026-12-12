package service

import (
	"context"
	"errors"
	"fmt"
	"net/url"
	"regexp"
	"strconv"
	"strings"
)

const (
	tmdbPersonIDPrefix    = "person~tmdb~"
	tmdbProfileTagPrefix  = "tmdb:"
	tmdbProfileTagVersion = "p2"
	tmdbPeopleMax         = 80
)

var tmdbProfilePathRE = regexp.MustCompile(`^/[A-Za-z0-9._-]+$`)

type TMDbCreditCast struct {
	ID          int    `json:"id"`
	Name        string `json:"name"`
	Character   string `json:"character"`
	ProfilePath string `json:"profile_path"`
	Order       int    `json:"order"`

	// 采集人员结构化数据时用到的字段；GetPeople 不读，保留在同一结构体
	// 里避免再定义一份几乎一样的响应类型。
	Popularity         float64 `json:"popularity"`
	KnownForDepartment string  `json:"known_for_department"`
	Gender             int     `json:"gender"`

	Roles []struct {
		Character string `json:"character"`
	} `json:"roles"`
}

type TMDbCreditCrew struct {
	ID          int    `json:"id"`
	Name        string `json:"name"`
	Job         string `json:"job"`
	Department  string `json:"department"`
	ProfilePath string `json:"profile_path"`

	Popularity         float64 `json:"popularity"`
	KnownForDepartment string  `json:"known_for_department"`
	Gender             int     `json:"gender"`

	Jobs []struct {
		Job string `json:"job"`
	} `json:"jobs"`
}

type TMDbCredits struct {
	Cast []TMDbCreditCast `json:"cast"`
	Crew []TMDbCreditCrew `json:"crew"`

	// GuestStars 只出现在单集 credits 响应里
	// （/tv/{id}/season/{s}/episode/{e}/credits）。单集的主要出场演员常常只
	// 登记在这一栏，不并进 Cast 会让剧集详情页大面积缺人。
	GuestStars []TMDbCreditCast `json:"guest_stars"`
}

// Empty 报告这份演职员表是否没有任何可落库的条目。
// media/tv 详情里 credits 与 aggregate_credits 可能同时出现，也可能都为空。
func (c TMDbCredits) Empty() bool {
	return len(c.Cast) == 0 && len(c.Crew) == 0 && len(c.GuestStars) == 0
}

// tmdbGuestStarOrderBase 是 guest_stars 并入 cast 后的起始排序号。
//
// 正式演员的 order 是 TMDb 的 billing 顺序（0 起），客串排在后面才不会把
// 主演挤出片头；1000 只要求「比任何真实 order 大」，不参与任何业务计算。
const tmdbGuestStarOrderBase = 1000

// GetEpisodeCredits 拉取单集演职员（/tv/{id}/season/{s}/episode/{e}/credits）。
//
// 返回的 Cast 里已经并进了 guest_stars（见 mergeGuestStars）。TMDb 没有该集
// （404）时返回 (nil, nil)，与其他「查不到」的统一口径一致；网络错误才返回
// error。调用方负责限流，这里不自己 wait。
func (t *TMDbProvider) GetEpisodeCredits(ctx context.Context, tvID, seasonNum, episodeNum int) (*TMDbCredits, error) {
	if t == nil || t.cfg == nil || tvID <= 0 || seasonNum <= 0 || episodeNum <= 0 {
		return nil, nil
	}
	apiKey := strings.TrimSpace(t.resolveAPIKey(ctx))
	if apiKey == "" {
		return nil, nil
	}
	q := url.Values{}
	q.Set("api_key", apiKey)
	q.Set("language", "zh-CN")
	endpoint := t.resolveBaseURL(ctx) +
		"/tv/" + strconv.Itoa(tvID) +
		"/season/" + strconv.Itoa(seasonNum) +
		"/episode/" + strconv.Itoa(episodeNum) +
		"/credits?" + q.Encode()
	var out TMDbCredits
	if err := t.getJSON(ctx, endpoint, &out); err != nil {
		if errors.Is(err, errTMDbNotFound) {
			return nil, nil
		}
		return nil, err
	}
	out.mergeGuestStars()
	return &out, nil
}

// mergeGuestStars 把 guest_stars 并进 Cast，按人员 id 去重。
//
// 同一人既在 cast 又在 guest_stars 时保留 cast 那条——它的 order 才是真实
// 排序，客串条的 order 是本地补的 1000+。合并后清空 GuestStars，避免同一份
// 结构体被二次调用时重复追加。
func (c *TMDbCredits) mergeGuestStars() {
	if c == nil || len(c.GuestStars) == 0 {
		return
	}
	seen := make(map[int]struct{}, len(c.Cast))
	for _, cast := range c.Cast {
		seen[cast.ID] = struct{}{}
	}
	order := tmdbGuestStarOrderBase
	for _, guest := range c.GuestStars {
		if guest.ID <= 0 || strings.TrimSpace(guest.Name) == "" {
			continue
		}
		if _, ok := seen[guest.ID]; ok {
			continue
		}
		guest.Order = order
		order++
		c.Cast = append(c.Cast, guest)
	}
	c.GuestStars = nil
}

// GetPeople fetches cast/crew for a movie or series from TMDb. Nothing is
// persisted; callers should keep the returned entries in a short-lived cache.
func (t *TMDbProvider) GetPeople(ctx context.Context, tmdbID int, mediaType string) ([]map[string]any, error) {
	if t == nil || t.cfg == nil || tmdbID <= 0 {
		return nil, nil
	}
	apiKey := t.resolveAPIKey(ctx)
	if strings.TrimSpace(apiKey) == "" {
		return nil, nil
	}
	mediaType = strings.ToLower(strings.TrimSpace(mediaType))
	endpoint := "/movie/" + strconv.Itoa(tmdbID) + "/credits"
	if mediaType == "tv" {
		endpoint = "/tv/" + strconv.Itoa(tmdbID) + "/aggregate_credits"
	}
	q := url.Values{}
	q.Set("api_key", apiKey)
	q.Set("language", "zh-CN")
	var out TMDbCredits
	if err := t.getJSON(ctx, t.resolveBaseURL(ctx)+endpoint+"?"+q.Encode(), &out); err != nil {
		return nil, err
	}

	people := make([]map[string]any, 0, 32)
	seen := map[string]int{}
	for _, cast := range out.Cast {
		name := strings.TrimSpace(cast.Name)
		if name == "" || cast.ID <= 0 {
			continue
		}
		role := strings.TrimSpace(cast.Character)
		if role == "" {
			for _, item := range cast.Roles {
				if role = strings.TrimSpace(item.Character); role != "" {
					break
				}
			}
		}
		if role == "" {
			role = "Actor"
		}
		person := newTMDbPerson(cast.ID, name, "Actor", role, cast.ProfilePath)
		key := personIdentity(person)
		if idx, ok := seen[key]; ok {
			mergePersonRole(people[idx], role)
			continue
		}
		seen[key] = len(people)
		people = append(people, person)
		if len(people) >= tmdbPeopleMax {
			break
		}
	}

	for _, crew := range out.Crew {
		name := strings.TrimSpace(crew.Name)
		if name == "" || crew.ID <= 0 {
			continue
		}
		jobs := make([]string, 0, 1+len(crew.Jobs))
		if strings.TrimSpace(crew.Job) != "" {
			jobs = append(jobs, strings.TrimSpace(crew.Job))
		}
		for _, item := range crew.Jobs {
			if job := strings.TrimSpace(item.Job); job != "" {
				jobs = append(jobs, job)
			}
		}
		jobs = deduplicateNonEmpty(jobs)
		added := false
		for _, job := range jobs {
			personType := embyPersonTypeForJob(job)
			if personType == "" {
				continue
			}
			person := newTMDbPerson(crew.ID, name, personType, job, crew.ProfilePath)
			key := personIdentity(person)
			if idx, ok := seen[key]; ok {
				mergePersonRole(people[idx], job)
			} else if len(people) < tmdbPeopleMax {
				seen[key] = len(people)
				people = append(people, person)
			}
			added = true
		}
		if !added && len(people) >= tmdbPeopleMax {
			break
		}
	}
	return people, nil
}

func newTMDbPerson(personID int, name, personType, role, profilePath string) map[string]any {
	person := map[string]any{
		"Id":   tmdbPersonID(personID),
		"Name": name,
		"Type": personType,
		"Role": role,
	}
	if tag := tmdbProfileTag(profilePath); tag != "" {
		person["PrimaryImageTag"] = tag
	}
	return person
}

func personIdentity(person map[string]any) string {
	return fmt.Sprint(person["Id"]) + ":" + fmt.Sprint(person["Type"])
}

func mergePersonRole(person map[string]any, role string) {
	role = strings.TrimSpace(role)
	if role == "" {
		return
	}
	existing := strings.TrimSpace(fmt.Sprint(person["Role"]))
	if existing == "" {
		person["Role"] = role
		return
	}
	for _, part := range strings.Split(existing, " / ") {
		if strings.EqualFold(strings.TrimSpace(part), role) {
			return
		}
	}
	person["Role"] = existing + " / " + role
}

func deduplicateNonEmpty(values []string) []string {
	out := make([]string, 0, len(values))
	seen := map[string]bool{}
	for _, value := range values {
		value = strings.TrimSpace(value)
		key := strings.ToLower(value)
		if value == "" || seen[key] {
			continue
		}
		seen[key] = true
		out = append(out, value)
	}
	return out
}

func embyPersonTypeForJob(job string) string {
	switch strings.ToLower(strings.TrimSpace(job)) {
	case "director":
		return "Director"
	case "writer", "screenplay", "story", "teleplay", "author":
		return "Writer"
	case "producer", "executive producer", "co-producer", "associate producer":
		return "Producer"
	case "composer", "original music composer", "music":
		return "Composer"
	default:
		return ""
	}
}

func tmdbPersonID(personID int) string {
	return tmdbPersonIDPrefix + strconv.Itoa(personID)
}

func parseTMDbPersonID(id string) (int, bool) {
	id = strings.TrimSpace(id)
	if !strings.HasPrefix(id, tmdbPersonIDPrefix) {
		return 0, false
	}
	raw := strings.TrimPrefix(id, tmdbPersonIDPrefix)
	personID, err := strconv.Atoi(raw)
	return personID, err == nil && personID > 0
}

func tmdbProfileTag(profilePath string) string {
	profilePath = strings.TrimSpace(profilePath)
	if !tmdbProfilePathRE.MatchString(profilePath) {
		return ""
	}
	return tmdbProfileTagPrefix + profilePath + "?" + tmdbProfileTagVersion
}

func tmdbProfilePathFromTag(tag string) string {
	tag = strings.TrimSpace(tag)
	if !strings.HasPrefix(tag, tmdbProfileTagPrefix) {
		return ""
	}
	profilePath := strings.TrimPrefix(tag, tmdbProfileTagPrefix)
	if idx := strings.IndexByte(profilePath, '?'); idx >= 0 {
		profilePath = profilePath[:idx]
	}
	if !tmdbProfilePathRE.MatchString(profilePath) {
		return ""
	}
	return profilePath
}

// ProfileImageURL builds the public TMDb image CDN URL for a profile path.
func (t *TMDbProvider) ProfileImageURL(profilePath string) string {
	if t == nil || !tmdbProfilePathRE.MatchString(strings.TrimSpace(profilePath)) {
		return ""
	}
	return strings.TrimRight(t.imgCDN, "/") + "/w300" + strings.TrimSpace(profilePath)
}

// PersonProfilePathByID resolves a person's current profile path directly
// from TMDb. Used when the client does not return the PrimaryImageTag.
func (t *TMDbProvider) PersonProfilePathByID(ctx context.Context, personID int) (string, error) {
	if t == nil || t.cfg == nil || personID <= 0 {
		return "", nil
	}
	apiKey := t.resolveAPIKey(ctx)
	if strings.TrimSpace(apiKey) == "" {
		return "", nil
	}
	q := url.Values{}
	q.Set("api_key", apiKey)
	q.Set("language", "zh-CN")
	endpoint := t.resolveBaseURL(ctx) + "/person/" + strconv.Itoa(personID) + "?" + q.Encode()
	var out struct {
		ProfilePath string `json:"profile_path"`
	}
	if err := t.getJSON(ctx, endpoint, &out); err != nil {
		return "", err
	}
	return strings.TrimSpace(out.ProfilePath), nil
}
