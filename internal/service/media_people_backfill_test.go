package service

import (
	"testing"

	"github.com/truewhile/MeBox/internal/model"
	"github.com/truewhile/MeBox/internal/repository"
)

// TestBackfillMediaPersonTMDBIDs 覆盖一次性回填：人员已有 tmdb id、关系行还是 0
// 时必须回填；没有 tmdb id 的人员保持原样；重复执行不再产生更新。
func TestBackfillMediaPersonTMDBIDs(t *testing.T) {
	db := newServiceTestDB(t, &model.Person{}, &model.MediaPerson{}, &model.Setting{})
	repos := repository.New(db)

	withID := model.Person{ID: "p-with", Name: "有ID", TMDBPersonID: 4242}
	withoutID := model.Person{ID: "p-none", Name: "无ID"}
	for _, p := range []model.Person{withID, withoutID} {
		if err := db.Create(&p).Error; err != nil {
			t.Fatalf("create person: %v", err)
		}
	}
	rows := []model.MediaPerson{
		{ID: "r1", MediaID: "m1", PersonID: withID.ID, Kind: model.MediaPersonKindCast, Job: ""},
		{ID: "r2", MediaID: "m2", PersonID: withID.ID, Kind: model.MediaPersonKindCast, Job: ""},
		{ID: "r3", MediaID: "m1", PersonID: withoutID.ID, Kind: model.MediaPersonKindCast, Job: ""},
	}
	for i := range rows {
		if err := db.Create(&rows[i]).Error; err != nil {
			t.Fatalf("create media person: %v", err)
		}
	}

	container := &Container{Repo: repos, Log: nil}
	updated, err := container.BackfillMediaPersonTMDBIDs(t.Context())
	if err != nil {
		t.Fatalf("backfill: %v", err)
	}
	if updated != 2 {
		t.Fatalf("updated = %d, want 2", updated)
	}

	check := func(id string, want int64) {
		t.Helper()
		var row model.MediaPerson
		if err := db.First(&row, "id = ?", id).Error; err != nil {
			t.Fatalf("load %s: %v", id, err)
		}
		if row.TMDBPersonID != want {
			t.Fatalf("%s tmdb_person_id = %d, want %d", id, row.TMDBPersonID, want)
		}
	}
	check("r1", 4242)
	check("r2", 4242)
	check("r3", 0)

	// 第二次执行应被 setting 标记短路。
	if again, err := container.BackfillMediaPersonTMDBIDs(t.Context()); err != nil || again != 0 {
		t.Fatalf("second run = %d, %v; want 0, nil", again, err)
	}
}

// TestAdoptPersonTMDBIDSyncsMediaPeople 覆盖收养路径：给本地人员认领 TMDb id 时，
// 关系行必须同步更新，否则新写入的行同样会停在 0。
func TestAdoptPersonTMDBIDSyncsMediaPeople(t *testing.T) {
	db := newServiceTestDB(t, &model.Person{}, &model.MediaPerson{})
	repos := repository.New(db)

	person := model.Person{ID: "p-local", Name: "本地人员", Source: model.PersonSourceLocal}
	if err := db.Create(&person).Error; err != nil {
		t.Fatalf("create person: %v", err)
	}
	rel := model.MediaPerson{ID: "r1", MediaID: "m1", PersonID: person.ID, Kind: model.MediaPersonKindCast}
	if err := db.Create(&rel).Error; err != nil {
		t.Fatalf("create media person: %v", err)
	}

	if _, err := repos.Person.AdoptPersonTMDBID(t.Context(), person.ID, repository.PersonAdoptPatch{
		TMDBPersonID: 777,
		Name:         "本地人员",
		ProfileURL:   "https://example.com/x.jpg",
	}); err != nil {
		t.Fatalf("adopt: %v", err)
	}

	var got model.MediaPerson
	if err := db.First(&got, "id = ?", rel.ID).Error; err != nil {
		t.Fatalf("load relation: %v", err)
	}
	if got.TMDBPersonID != 777 {
		t.Fatalf("relation tmdb_person_id = %d, want 777", got.TMDBPersonID)
	}
}
