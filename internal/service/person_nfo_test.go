package service

import (
	"context"
	"testing"

	"go.uber.org/zap"
	"gorm.io/gorm"

	"github.com/truewhile/MeBox/internal/config"
	"github.com/truewhile/MeBox/internal/model"
	"github.com/truewhile/MeBox/internal/repository"
)

// newLocalPeopleFixture 起一套只含内存库的人员服务。
//
// NFO 演员入库这条路不碰 TMDb，所以不注入 provider、不需要假 HTTP 服务；
// limiter 间隔置 0 只是防止后续用例混进 TMDb 调用时等 250ms。
func newLocalPeopleFixture(t *testing.T) (*PersonSyncService, *gorm.DB) {
	t.Helper()
	db := newServiceTestDB(t)
	svc := NewPersonSyncService(&config.Config{}, zap.NewNop(), repository.New(db))
	svc.limiter = newTMDbRateLimiter(0)
	return svc, db
}

// loadCastRelation 取一条 cast 关系行，取不到直接判定用例失败。
func loadCastRelation(t *testing.T, db *gorm.DB, mediaID string) model.MediaPerson {
	t.Helper()
	var rel model.MediaPerson
	if err := db.Where("media_id = ? AND kind = ?", mediaID, model.MediaPersonKindCast).First(&rel).Error; err != nil {
		t.Fatalf("load cast relation: %v", err)
	}
	return rel
}

// TestSyncLocalPeoplePersistsActors 覆盖「NFO 演员入库」：新建 source=local 的
// 人员行 + 带上中文角色名的 cast 关系行。
func TestSyncLocalPeoplePersistsActors(t *testing.T) {
	svc, db := newLocalPeopleFixture(t)
	actors := []nfoActor{
		{Name: "张三", Role: "李四"},
		{Name: "王五", Role: "赵六"},
	}

	res, err := svc.SyncLocalPeople(context.Background(), "m-1", actors)
	if err != nil {
		t.Fatalf("sync local people: %v", err)
	}
	if res.Persons != 2 || res.Cast != 2 || res.Crew != 0 {
		t.Fatalf("result = %#v, want persons=2 cast=2 crew=0", res)
	}

	var persons []model.Person
	if err := db.Order("name ASC").Find(&persons).Error; err != nil {
		t.Fatalf("load persons: %v", err)
	}
	if len(persons) != 2 {
		t.Fatalf("persons = %d, want 2", len(persons))
	}
	for _, p := range persons {
		if p.Source != model.PersonSourceLocal {
			t.Fatalf("source = %q, want %q", p.Source, model.PersonSourceLocal)
		}
		if p.TMDBPersonID != 0 {
			t.Fatalf("tmdb_person_id = %d, want 0（NFO 行不该带 TMDb id）", p.TMDBPersonID)
		}
	}

	var rels []model.MediaPerson
	if err := db.Order("billing_order ASC").Find(&rels).Error; err != nil {
		t.Fatalf("load relations: %v", err)
	}
	if len(rels) != 2 {
		t.Fatalf("media_people = %d, want 2", len(rels))
	}
	if rels[0].Role != "李四" || rels[0].Order != 0 {
		t.Fatalf("第一条关系 = %#v, want role=李四 order=0", rels[0])
	}
	if rels[1].Role != "赵六" || rels[1].Order != 1 {
		t.Fatalf("第二条关系 = %#v, want role=赵六 order=1", rels[1])
	}
}

// TestSyncLocalPeopleIdempotent 覆盖幂等：同一份 NFO 跑两次，人员行不增加、
// 关系行不重复。
func TestSyncLocalPeopleIdempotent(t *testing.T) {
	svc, db := newLocalPeopleFixture(t)
	actors := []nfoActor{{Name: "张三", Role: "李四"}, {Name: "王五", Role: "赵六"}}

	for i := 0; i < 2; i++ {
		if _, err := svc.SyncLocalPeople(context.Background(), "m-1", actors); err != nil {
			t.Fatalf("sync local people #%d: %v", i+1, err)
		}
	}

	if got := countRows(t, db, &model.Person{}); got != 2 {
		t.Fatalf("persons = %d, want 2", got)
	}
	if got := countRows(t, db, &model.MediaPerson{}); got != 2 {
		t.Fatalf("media_people = %d, want 2", got)
	}
}

// TestSyncLocalPeoplePrefersChineseRole 覆盖角色名的中文优先：
// 先有 TMDb 英文角色名再写 NFO 中文 → 变中文；反过来不覆盖中文。
func TestSyncLocalPeoplePrefersChineseRole(t *testing.T) {
	t.Run("英文先写中文后到", func(t *testing.T) {
		svc, db := newLocalPeopleFixture(t)
		// TMDb 采集出来的行：有 tmdb id，角色名是英文。
		stored, err := svc.repo.UpsertPerson(context.Background(), &model.Person{
			Name: "姜武", TMDBPersonID: 101, Source: model.PersonSourceTMDB,
		})
		if err != nil {
			t.Fatalf("seed tmdb person: %v", err)
		}
		if err := svc.repo.UpsertMediaPerson(context.Background(), &model.MediaPerson{
			MediaID: "m-1", PersonID: stored.ID, Kind: model.MediaPersonKindCast,
			Role: "Wang Yongzhang", Order: 0, TMDBPersonID: 101,
		}); err != nil {
			t.Fatalf("seed tmdb relation: %v", err)
		}

		if _, err := svc.SyncLocalPeople(context.Background(), "m-1", []nfoActor{{Name: "姜武", Role: "王永章"}}); err != nil {
			t.Fatalf("sync local people: %v", err)
		}

		rel := loadCastRelation(t, db, "m-1")
		if rel.Role != "王永章" {
			t.Fatalf("role = %q, want 王永章（中文应覆盖英文）", rel.Role)
		}
	})

	t.Run("中文已有英文后到", func(t *testing.T) {
		svc, db := newLocalPeopleFixture(t)
		// NFO 先写入中文角色名。
		if _, err := svc.SyncLocalPeople(context.Background(), "m-1", []nfoActor{{Name: "姜武", Role: "王永章"}}); err != nil {
			t.Fatalf("sync local people: %v", err)
		}
		person, err := svc.repo.FindPersonByNameExact(context.Background(), "姜武")
		if err != nil || person == nil {
			t.Fatalf("find person: %v %#v", err, person)
		}

		// 模拟 TMDb 重抓：同名行被收养后写入英文角色名。
		if err := svc.repo.UpsertMediaPerson(context.Background(), &model.MediaPerson{
			MediaID: "m-1", PersonID: person.ID, Kind: model.MediaPersonKindCast,
			Role: preferCJK(loadCastRelation(t, db, "m-1").Role, "Wang Yongzhang"), Order: 0,
		}); err != nil {
			t.Fatalf("rewrite relation: %v", err)
		}

		rel := loadCastRelation(t, db, "m-1")
		if rel.Role != "王永章" {
			t.Fatalf("role = %q, want 王永章（英文不能覆盖中文）", rel.Role)
		}
	})
}

// TestSyncLocalPeopleReusesTMDBPerson 覆盖同名复用：TMDb 已有「姜武」时，
// NFO 里的「姜武」复用它，不新建行，关系行沿用它的 tmdb id。
func TestSyncLocalPeopleReusesTMDBPerson(t *testing.T) {
	svc, db := newLocalPeopleFixture(t)
	tmdbPerson, err := svc.repo.UpsertPerson(context.Background(), &model.Person{
		Name: "姜武", TMDBPersonID: 101, Source: model.PersonSourceTMDB,
	})
	if err != nil {
		t.Fatalf("seed tmdb person: %v", err)
	}

	res, err := svc.SyncLocalPeople(context.Background(), "m-1", []nfoActor{{Name: "姜武", Role: "杨芳"}})
	if err != nil {
		t.Fatalf("sync local people: %v", err)
	}
	if res.Cast != 1 {
		t.Fatalf("cast = %d, want 1", res.Cast)
	}

	if got := countRows(t, db, &model.Person{}); got != 1 {
		t.Fatalf("persons = %d, want 1（同名应复用，不新建）", got)
	}
	rel := loadCastRelation(t, db, "m-1")
	if rel.PersonID != tmdbPerson.ID {
		t.Fatalf("person_id = %q, want %q", rel.PersonID, tmdbPerson.ID)
	}
	if rel.TMDBPersonID != 101 {
		t.Fatalf("关系的 tmdb_person_id = %d, want 101", rel.TMDBPersonID)
	}
	if rel.Role != "杨芳" {
		t.Fatalf("role = %q, want 杨芳", rel.Role)
	}
}

// TestSyncLocalPeopleEmptyActorsNoop 覆盖空列表：不报错、不动已经写入的行。
func TestSyncLocalPeopleEmptyActorsNoop(t *testing.T) {
	svc, db := newLocalPeopleFixture(t)

	res, err := svc.SyncLocalPeople(context.Background(), "m-1", nil)
	if err != nil {
		t.Fatalf("空列表不该报错: %v", err)
	}
	if res != (PersonSyncResult{}) {
		t.Fatalf("result = %#v, want zero", res)
	}
	if got := countRows(t, db, &model.Person{}); got != 0 {
		t.Fatalf("persons = %d, want 0", got)
	}

	// 已有本地关系时再传空列表，同样不能清空。
	if _, err := svc.SyncLocalPeople(context.Background(), "m-1", []nfoActor{{Name: "张三", Role: "李四"}}); err != nil {
		t.Fatalf("sync local people: %v", err)
	}
	if _, err := svc.SyncLocalPeople(context.Background(), "m-1", []nfoActor{}); err != nil {
		t.Fatalf("空列表不该报错: %v", err)
	}
	if got := countRows(t, db, &model.MediaPerson{}); got != 1 {
		t.Fatalf("media_people = %d, want 1（空列表不能清空关系）", got)
	}
}

// TestSyncLocalPeopleKeepsTMDBRelations 覆盖两条数据源共存：NFO 清理只删
// 「本地来源且本次列表里没有」的关系，TMDb 写入的行必须留着。
func TestSyncLocalPeopleKeepsTMDBRelations(t *testing.T) {
	svc, db := newLocalPeopleFixture(t)
	tmdbPerson, err := svc.repo.UpsertPerson(context.Background(), &model.Person{
		Name: "姜武", TMDBPersonID: 101, Source: model.PersonSourceTMDB,
	})
	if err != nil {
		t.Fatalf("seed tmdb person: %v", err)
	}
	if err := svc.repo.UpsertMediaPerson(context.Background(), &model.MediaPerson{
		MediaID: "m-1", PersonID: tmdbPerson.ID, Kind: model.MediaPersonKindCast,
		Role: "Wang Yongzhang", TMDBPersonID: 101,
	}); err != nil {
		t.Fatalf("seed tmdb relation: %v", err)
	}

	// 首轮 NFO 有两个本地演员。
	if _, err := svc.SyncLocalPeople(context.Background(), "m-1", []nfoActor{
		{Name: "张三", Role: "李四"},
		{Name: "王五", Role: "赵六"},
	}); err != nil {
		t.Fatalf("sync local people: %v", err)
	}
	if got := countRows(t, db, &model.MediaPerson{}); got != 3 {
		t.Fatalf("media_people = %d, want 3", got)
	}

	// NFO 改了演员表：只剩张三。
	if _, err := svc.SyncLocalPeople(context.Background(), "m-1", []nfoActor{{Name: "张三", Role: "李四"}}); err != nil {
		t.Fatalf("sync local people #2: %v", err)
	}

	var rels []model.MediaPerson
	if err := db.Order("person_id ASC").Find(&rels).Error; err != nil {
		t.Fatalf("load relations: %v", err)
	}
	if len(rels) != 2 {
		t.Fatalf("media_people = %d, want 2（王五的本地关系应被清理）", len(rels))
	}
	kept := false
	for _, rel := range rels {
		if rel.PersonID == tmdbPerson.ID {
			kept = true
		}
	}
	if !kept {
		t.Fatalf("TMDb 关系被 NFO 清理误删: %#v", rels)
	}
	// 被清掉的关系不留孤儿人员行（人员行本身不删，只删关系）。
	if got := countRows(t, db, &model.Person{}); got != 3 {
		t.Fatalf("persons = %d, want 3（人员行不在清理范围内）", got)
	}
}

// TestMetadataFromDocCarriesActors 覆盖「LocalMetadata 不丢演员」：
// NFO 解析出来的 <actor> 必须原样带到扫描入库那一步。
func TestMetadataFromDocCarriesActors(t *testing.T) {
	doc := &nfoDocument{
		Title:  "测试影片",
		Actors: []nfoActor{{Name: "张三", Role: "李四"}, {Name: "王五", Role: "赵六"}},
	}
	meta := metadataFromDoc(doc, "", false)
	if meta == nil {
		t.Fatal("metadataFromDoc 返回 nil")
	}
	if len(meta.Actors) != 2 {
		t.Fatalf("actors = %d, want 2", len(meta.Actors))
	}
	if meta.Actors[0].Name != "张三" || meta.Actors[0].Role != "李四" {
		t.Fatalf("actors[0] = %#v, want 张三/李四", meta.Actors[0])
	}
}
