package service

import (
	"crypto/sha1"
	"encoding/hex"
	"testing"

	"go.uber.org/zap"

	"github.com/truewhile/MeBox/internal/config"
	"github.com/truewhile/MeBox/internal/model"
)

// seedPersonMedia 建一条媒体 + 一位演员 + 一位导演，返回媒体行。
func seedPersonMedia(t *testing.T, svc *EmbyService) *model.Media {
	t.Helper()
	media := &model.Media{
		Base:  model.Base{ID: "media-people-store"},
		Title: "落库演职员",
		Path:  "/media/movies/store.mkv",
		Year:  2024,
	}
	if err := svc.repo.Media.Upsert(t.Context(), media); err != nil {
		t.Fatalf("upsert media: %v", err)
	}

	actor := &model.Person{
		ID:           "person-actor",
		Name:         "演员乙",
		TMDBPersonID: 9002,
		Source:       model.PersonSourceTMDB,
	}
	if _, err := svc.repo.Person.UpsertPerson(t.Context(), actor); err != nil {
		t.Fatalf("upsert actor: %v", err)
	}
	director := &model.Person{
		ID:           "person-director",
		Name:         "导演甲",
		TMDBPersonID: 9001,
		Source:       model.PersonSourceTMDB,
		ProfileURL:   "https://image.example/t/p/w300/director.jpg",
	}
	if _, err := svc.repo.Person.UpsertPerson(t.Context(), director); err != nil {
		t.Fatalf("upsert director: %v", err)
	}

	relations := []*model.MediaPerson{
		{MediaID: media.ID, PersonID: actor.ID, Kind: model.MediaPersonKindCast, Role: "主角", Order: 0, TMDBPersonID: actor.TMDBPersonID},
		{MediaID: media.ID, PersonID: director.ID, Kind: model.MediaPersonKindCrew, Job: "Director", Department: "Directing", TMDBPersonID: director.TMDBPersonID},
	}
	for _, rel := range relations {
		if err := svc.repo.Person.UpsertMediaPerson(t.Context(), rel); err != nil {
			t.Fatalf("upsert relation: %v", err)
		}
	}
	return media
}

// TestItemPayloadPeopleUsesPersonStore 钉住 Emby 条目 People 的数据来源：
// 一旦 media_people 有数据，就必须用 model.EmbyPerson 的形状下发，而不是
// 再去请求 TMDb。
func TestItemPayloadPeopleUsesPersonStore(t *testing.T) {
	svc := newTestEmbyService(t)
	svc.SetPersonQuery(NewPersonQueryService(&config.Config{}, zap.NewNop(), svc.repo))
	media := seedPersonMedia(t, svc)

	payload := svc.itemPayload(t.Context(), media, false, 0, true, true)
	people, ok := payload["People"].([]model.EmbyPerson)
	if !ok {
		t.Fatalf("People 类型 = %T, want []model.EmbyPerson", payload["People"])
	}
	if len(people) != 2 {
		t.Fatalf("People 条数 = %d, want 2: %#v", len(people), people)
	}

	// cast 在前、crew 在后：media_people 的 kind 升序即 cast < crew。
	actor := people[0]
	if actor.Id != "person-actor" || actor.Name != "演员乙" || actor.Role != "主角" || actor.Type != "Actor" {
		t.Fatalf("演员条目 = %#v", actor)
	}
	if actor.PrimaryImageTag != "" {
		t.Fatalf("没有头像时不该给 PrimaryImageTag，得到 %q", actor.PrimaryImageTag)
	}

	director := people[1]
	if director.Id != "person-director" || director.Type != "Director" || director.Role != "Director" {
		t.Fatalf("导演条目 = %#v", director)
	}
	wantTag := wantPersonImageTag("https://image.example/t/p/w300/director.jpg")
	if director.PrimaryImageTag != wantTag {
		t.Fatalf("PrimaryImageTag = %q, want %q", director.PrimaryImageTag, wantTag)
	}
}

// wantPersonImageTag 独立算一遍 sha1 前 8 位，避免用被测实现给自己做断言。
func wantPersonImageTag(raw string) string {
	sum := sha1.Sum([]byte(raw))
	return hex.EncodeToString(sum[:])[:8]
}

// TestPeopleForMediaKeepsBillingOrder 确认媒体演职员按 cast → crew、order 升序排列。
func TestPeopleForMediaKeepsBillingOrder(t *testing.T) {
	svc := newTestEmbyService(t)
	query := NewPersonQueryService(&config.Config{}, zap.NewNop(), svc.repo)
	media := seedPersonMedia(t, svc)

	views, err := query.PeopleForMedia(t.Context(), media.ID)
	if err != nil {
		t.Fatalf("PeopleForMedia: %v", err)
	}
	if len(views) != 2 {
		t.Fatalf("views = %d, want 2: %#v", len(views), views)
	}
	if views[0].Kind != model.MediaPersonKindCast || views[0].Character != "主角" {
		t.Fatalf("首条应是演员: %#v", views[0])
	}
	if views[1].Role != "Director" || views[1].Character != "Director" {
		t.Fatalf("次条应是导演: %#v", views[1])
	}
}

// TestPersonSearchAndDetail 覆盖 /api/persons 依赖的搜索与详情组装。
func TestPersonSearchAndDetail(t *testing.T) {
	svc := newTestEmbyService(t)
	query := NewPersonQueryService(&config.Config{}, zap.NewNop(), svc.repo)
	media := seedPersonMedia(t, svc)

	items, total, err := query.Search(t.Context(), "", 0, 20)
	if err != nil {
		t.Fatalf("Search: %v", err)
	}
	if total != 2 || len(items) != 2 {
		t.Fatalf("total=%d items=%d, want 2/2", total, len(items))
	}

	hits, hitTotal, err := query.Search(t.Context(), "演员", 0, 20)
	if err != nil {
		t.Fatalf("Search 演员: %v", err)
	}
	if hitTotal != 1 || len(hits) != 1 || hits[0].Name != "演员乙" {
		t.Fatalf("搜索命中 = %#v total=%d", hits, hitTotal)
	}

	detail, err := query.Detail(t.Context(), "person-actor")
	if err != nil {
		t.Fatalf("Detail: %v", err)
	}
	if detail == nil || detail.Name != "演员乙" {
		t.Fatalf("detail = %#v", detail)
	}
	if len(detail.Credits) != 1 {
		t.Fatalf("credits = %d, want 1: %#v", len(detail.Credits), detail.Credits)
	}
	credit := detail.Credits[0]
	if credit.MediaID != media.ID || credit.Title != "落库演职员" || credit.Character != "主角" || credit.Year != 2024 {
		t.Fatalf("credit = %#v", credit)
	}

	if missing, err := query.Detail(t.Context(), "person-missing"); err != nil || missing != nil {
		t.Fatalf("未知 id 应返回 nil, 得到 %#v err=%v", missing, err)
	}
}
