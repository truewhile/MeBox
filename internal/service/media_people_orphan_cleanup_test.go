package service

import (
	"path/filepath"
	"testing"

	"go.uber.org/zap"

	"github.com/truewhile/MeBox/internal/config"
	"github.com/truewhile/MeBox/internal/model"
	"github.com/truewhile/MeBox/internal/repository"
)

// deleteMediaFixtures 造一部媒体 + 一个人员 + 三条关系行（其中一条属于另一部媒体）。
func deleteMediaFixtures(t *testing.T, repos *repository.Container) (*model.Media, *model.Media, *model.Person) {
	t.Helper()
	dir := t.TempDir()
	keep := model.Media{
		Base:  model.Base{ID: "media-keep"},
		Title: "另一部片",
		Path:  filepath.Join(dir, "keep.mkv"),
	}
	gone := model.Media{
		Base:  model.Base{ID: "media-gone"},
		Title: "待删片",
		Path:  filepath.Join(dir, "gone.mkv"),
	}
	for _, m := range []*model.Media{&keep, &gone} {
		if err := repos.DB.Create(m).Error; err != nil {
			t.Fatal(err)
		}
	}
	person := model.Person{ID: "person-1", Name: "示例演员", Source: model.PersonSourceTMDB, TMDBPersonID: 1001}
	if err := repos.DB.Create(&person).Error; err != nil {
		t.Fatal(err)
	}
	relations := []model.MediaPerson{
		{ID: "rel-gone-cast", MediaID: gone.ID, PersonID: person.ID, Kind: model.MediaPersonKindCast, Role: "主角"},
		{ID: "rel-gone-crew", MediaID: gone.ID, PersonID: person.ID, Kind: model.MediaPersonKindCrew, Job: "Director"},
		{ID: "rel-keep-cast", MediaID: keep.ID, PersonID: person.ID, Kind: model.MediaPersonKindCast, Role: "配角"},
	}
	for i := range relations {
		if err := repos.DB.Create(&relations[i]).Error; err != nil {
			t.Fatal(err)
		}
	}
	return &keep, &gone, &person
}

// 删 media 必须同步清掉 media_people，否则演职员关系会指向不存在的媒体。
func TestDeleteMediaCascadesMediaPeople(t *testing.T) {
	db := newServiceTestDB(t)
	repos := repository.New(db)
	keep, gone, _ := deleteMediaFixtures(t, repos)

	svc := NewMediaService(&config.Config{}, zap.NewNop(), repos)
	if err := svc.DeleteMedia(t.Context(), gone.ID, false); err != nil {
		t.Fatal(err)
	}

	var goneRows int64
	if err := db.Unscoped().Model(&model.MediaPerson{}).Where("media_id = ?", gone.ID).Count(&goneRows).Error; err != nil {
		t.Fatal(err)
	}
	if goneRows != 0 {
		t.Fatalf("media_people rows for deleted media = %d, want 0", goneRows)
	}
	var keepRows int64
	if err := db.Unscoped().Model(&model.MediaPerson{}).Where("media_id = ?", keep.ID).Count(&keepRows).Error; err != nil {
		t.Fatal(err)
	}
	if keepRows != 1 {
		t.Fatalf("media_people rows for kept media = %d, want 1（不许连坐删掉别的媒体）", keepRows)
	}
}

// 启动清理：删掉 media / person 已经物理不存在的行；软删除的媒体、正常关系不动。
func TestCleanupOrphanMediaPeople(t *testing.T) {
	db := newServiceTestDB(t)
	repos := repository.New(db)
	alive, tombstoned, person := deleteMediaFixtures(t, repos)

	// 墓碑行：STRM 改名留下的软删除行，关系必须保留（行恢复后还要用）。
	if err := db.Delete(&model.Media{}, "id = ?", tombstoned.ID).Error; err != nil {
		t.Fatal(err)
	}
	orphans := []model.MediaPerson{
		{ID: "rel-orphan-media", MediaID: "media-not-exist", PersonID: person.ID, Kind: model.MediaPersonKindCast},
		{ID: "rel-orphan-person", MediaID: alive.ID, PersonID: "person-not-exist", Kind: model.MediaPersonKindCast},
	}
	for i := range orphans {
		if err := db.Create(&orphans[i]).Error; err != nil {
			t.Fatal(err)
		}
	}

	container := &Container{Repo: repos, Log: zap.NewNop()}
	removed, err := container.CleanupOrphanMediaPeople(t.Context())
	if err != nil {
		t.Fatal(err)
	}
	if removed != 2 {
		t.Fatalf("removed = %d, want 2", removed)
	}
	var left int64
	if err := db.Unscoped().Model(&model.MediaPerson{}).Count(&left).Error; err != nil {
		t.Fatal(err)
	}
	if left != 3 {
		// keep 的 1 条 + 墓碑媒体的 2 条（fixture 里 rel-gone-*）：都不许删。
		t.Fatalf("media_people left = %d, want 3（正常关系与墓碑关系必须保留）", left)
	}
	for _, id := range []string{"rel-orphan-media", "rel-orphan-person"} {
		var count int64
		if err := db.Unscoped().Model(&model.MediaPerson{}).Where("id = ?", id).Count(&count).Error; err != nil {
			t.Fatal(err)
		}
		if count != 0 {
			t.Fatalf("%s still present", id)
		}
	}
	var mark model.Setting
	if err := db.Where("key = ?", mediaPeopleOrphanCleanupSettingKey).First(&mark).Error; err != nil {
		t.Fatalf("setting %s not written: %v", mediaPeopleOrphanCleanupSettingKey, err)
	}
}

// 幂等：setting 标记写好后重跑不再执行，新长出来的孤儿留给下一次版本清理。
func TestCleanupOrphanMediaPeopleIdempotent(t *testing.T) {
	db := newServiceTestDB(t)
	repos := repository.New(db)
	alive, _, person := deleteMediaFixtures(t, repos)
	container := &Container{Repo: repos, Log: zap.NewNop()}

	if err := db.Create(&model.MediaPerson{
		ID: "rel-orphan-1", MediaID: "media-missing-1", PersonID: person.ID, Kind: model.MediaPersonKindCast,
	}).Error; err != nil {
		t.Fatal(err)
	}
	if removed, err := container.CleanupOrphanMediaPeople(t.Context()); err != nil || removed != 1 {
		t.Fatalf("first run removed=%d err=%v, want 1", removed, err)
	}

	if err := db.Create(&model.MediaPerson{
		ID: "rel-orphan-2", MediaID: "media-missing-2", PersonID: person.ID, Kind: model.MediaPersonKindCast,
	}).Error; err != nil {
		t.Fatal(err)
	}
	again, err := container.CleanupOrphanMediaPeople(t.Context())
	if err != nil {
		t.Fatal(err)
	}
	if again != 0 {
		t.Fatalf("second run removed=%d, want 0（setting 标记后不再执行）", again)
	}
	var count int64
	if err := db.Unscoped().Model(&model.MediaPerson{}).Where("id = ?", "rel-orphan-2").Count(&count).Error; err != nil {
		t.Fatal(err)
	}
	if count != 1 {
		t.Fatalf("rel-orphan-2 count=%d, want 1（第二次不应删任何行）", count)
	}
	var aliveRows int64
	if err := db.Unscoped().Model(&model.MediaPerson{}).Where("media_id = ?", alive.ID).Count(&aliveRows).Error; err != nil {
		t.Fatal(err)
	}
	if aliveRows != 1 {
		t.Fatalf("normal relation rows = %d, want 1", aliveRows)
	}
}

// 事务性：删附属行失败时 media 行必须一起回滚，不许留下「媒体没了、关系还在」。
func TestDeleteMediaRollsBackWhenDependentDeleteFails(t *testing.T) {
	db := newServiceTestDB(t)
	if err := db.Exec(`CREATE TRIGGER block_media_people_delete BEFORE DELETE ON media_people
		BEGIN SELECT RAISE(ABORT, 'blocked by test'); END;`).Error; err != nil {
		t.Fatal(err)
	}
	repos := repository.New(db)
	_, gone, _ := deleteMediaFixtures(t, repos)

	svc := NewMediaService(&config.Config{}, zap.NewNop(), repos)
	err := svc.DeleteMedia(t.Context(), gone.ID, false)
	if err == nil {
		t.Fatal("DeleteMedia should fail when media_people delete is blocked")
	}

	var mediaCount int64
	if err := db.Unscoped().Model(&model.Media{}).Where("id = ?", gone.ID).Count(&mediaCount).Error; err != nil {
		t.Fatal(err)
	}
	if mediaCount != 1 {
		t.Fatalf("media row count = %d, want 1（删附属行失败必须整体回滚）", mediaCount)
	}
	var relationCount int64
	if err := db.Unscoped().Model(&model.MediaPerson{}).Where("media_id = ?", gone.ID).Count(&relationCount).Error; err != nil {
		t.Fatal(err)
	}
	if relationCount != 2 {
		t.Fatalf("media_people rows = %d, want 2", relationCount)
	}
}
