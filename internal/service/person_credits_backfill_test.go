package service

// 本文件锁定「演职员补采候选」的判定口径：候选是「没有任何一行绑到 TMDb 来源
// 人员」的媒体，而不是「media_people 里一行都没有」的媒体。
//
// 回归背景：NFO 入库先写一批 source='local' 的 cast 关系，旧判定会把这些媒体
// 永久排除在补采之外，TMDb credits 一次都跑不到（没有 crew、没有 TMDb 身份）。

import (
	"net/http"
	"testing"

	"github.com/truewhile/MeBox/internal/model"
)

// TestBackfillMediaPeopleIncludesMediaWithOnlyLocalPeople 覆盖候选判定：
// A（只有 NFO 写的 local 人员、没有 TMDb 绑定）必须被挑中补采；
// B（已有 TMDb 来源的人员关系）必须落选。
func TestBackfillMediaPeopleIncludesMediaWithOnlyLocalPeople(t *testing.T) {
	mux := http.NewServeMux()
	mux.HandleFunc("/movie/11", func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Content-Type", "application/json")
		_, _ = w.Write([]byte(personCreditsFixture))
	})
	scraper, persons, db := newPersonTriggerFixture(t, mux)

	localOnly := newScrapeFixtureMedia(t, db)
	bound := model.Media{
		LibraryID:    localOnly.LibraryID,
		Title:        "已绑 TMDb",
		Path:         "/media/movies/已绑.mkv",
		TMDbID:       11,
		ScrapeStatus: "matched",
	}
	if err := db.Create(&bound).Error; err != nil {
		t.Fatalf("create bound media: %v", err)
	}
	if err := db.Model(&model.Media{}).Where("id = ?", localOnly.ID).
		Updates(map[string]any{"tm_db_id": 11, "scrape_status": "matched"}).Error; err != nil {
		t.Fatalf("mark local-only media: %v", err)
	}

	// A：NFO 先写过 cast——source=local、tmdb_person_id 为空。
	nfoPerson, err := persons.repo.CreateLocalPerson(t.Context(), "本地演员")
	if err != nil {
		t.Fatalf("create local person: %v", err)
	}
	if err := persons.repo.UpsertMediaPerson(t.Context(), &model.MediaPerson{
		MediaID: localOnly.ID, PersonID: nfoPerson.ID,
		Kind: model.MediaPersonKindCast, Role: "本地角色",
	}); err != nil {
		t.Fatalf("seed local relation: %v", err)
	}

	// B：TMDb 采集过的人员关系。
	tmdbPerson, err := persons.repo.UpsertPerson(t.Context(), &model.Person{
		Name: "TMDb 演员", TMDBPersonID: 999, Source: model.PersonSourceTMDB,
	})
	if err != nil {
		t.Fatalf("upsert tmdb person: %v", err)
	}
	if err := persons.repo.UpsertMediaPerson(t.Context(), &model.MediaPerson{
		MediaID: bound.ID, PersonID: tmdbPerson.ID,
		Kind: model.MediaPersonKindCast, TMDBPersonID: 999,
	}); err != nil {
		t.Fatalf("seed tmdb relation: %v", err)
	}

	synced, err := scraper.BackfillMediaPeople(t.Context(), 10, 2)
	if err != nil {
		t.Fatalf("backfill: %v", err)
	}
	if synced != 1 {
		t.Fatalf("synced = %d, want 1（只有 A 该被补采）", synced)
	}

	var tmdbRels int64
	if err := db.Model(&model.MediaPerson{}).
		Joins("JOIN persons AS p ON p.id = media_people.person_id").
		Where("media_people.media_id = ? AND p.source = ?", localOnly.ID, model.PersonSourceTMDB).
		Count(&tmdbRels).Error; err != nil {
		t.Fatalf("count tmdb relations: %v", err)
	}
	// personCreditsFixture 是 1 个演员 + 1 个导演。
	if tmdbRels != 2 {
		t.Fatalf("A 的 TMDb 关系 = %d, want 2（cast+crew 都该补上）", tmdbRels)
	}

	var boundRels int64
	if err := db.Model(&model.MediaPerson{}).Where("media_id = ?", bound.ID).
		Count(&boundRels).Error; err != nil {
		t.Fatalf("count bound relations: %v", err)
	}
	if boundRels != 1 {
		t.Fatalf("B 的关系行 = %d, want 1（已有 TMDb 绑定的媒体不该被重采）", boundRels)
	}
}

// TestBackfillMediaPeopleSkipsMediaWithTMDBPeople 覆盖「已经采过」的判定：
// 只要有一行绑到 TMDb 来源人员，就不再补采（避免每次扫描重复打 TMDb）。
func TestBackfillMediaPeopleSkipsMediaWithTMDBPeople(t *testing.T) {
	scraper, persons, db := newPersonTriggerFixture(t, http.NewServeMux())
	media := newScrapeFixtureMedia(t, db)
	if err := db.Model(&model.Media{}).Where("id = ?", media.ID).
		Updates(map[string]any{"tm_db_id": 11, "scrape_status": "matched"}).Error; err != nil {
		t.Fatalf("mark media: %v", err)
	}
	person, err := persons.repo.UpsertPerson(t.Context(), &model.Person{
		Name: "已采演员", TMDBPersonID: 321, Source: model.PersonSourceTMDB,
	})
	if err != nil {
		t.Fatalf("upsert person: %v", err)
	}
	if err := persons.repo.UpsertMediaPerson(t.Context(), &model.MediaPerson{
		MediaID: media.ID, PersonID: person.ID, Kind: model.MediaPersonKindCast, TMDBPersonID: 321,
	}); err != nil {
		t.Fatalf("seed relation: %v", err)
	}

	synced, err := scraper.BackfillMediaPeople(t.Context(), 10, 2)
	if err != nil {
		t.Fatalf("backfill: %v", err)
	}
	if synced != 0 {
		t.Fatalf("synced = %d, want 0（已有 TMDb 人员关系的媒体必须落选）", synced)
	}
}
