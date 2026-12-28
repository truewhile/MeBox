package repository

import (
	"context"
	"testing"

	"github.com/glebarez/sqlite"
	"gorm.io/gorm"
	"gorm.io/gorm/logger"

	"github.com/truewhile/MeBox/internal/model"
)

// newPersonRepoTestDB 起一个内存库并迁移人员两张表。
func newPersonRepoTestDB(t *testing.T) *gorm.DB {
	t.Helper()
	db, err := gorm.Open(sqlite.Open(":memory:"), &gorm.Config{
		Logger: logger.Default.LogMode(logger.Silent),
	})
	if err != nil {
		t.Fatalf("open sqlite: %v", err)
	}
	sqlDB, err := db.DB()
	if err != nil {
		t.Fatalf("sql db: %v", err)
	}
	sqlDB.SetMaxOpenConns(1)
	t.Cleanup(func() { _ = sqlDB.Close() })
	if err := db.AutoMigrate(&model.Person{}, &model.MediaPerson{}); err != nil {
		t.Fatalf("migrate: %v", err)
	}
	return db
}

// TestListMediaCastPersonsSkipsPersonsWithoutProfileURL 验证按媒体取 cast 时，
// 没有远程头像地址的人不占 limit 名额。
//
// 库里 82% 的人员没有 profile_url；如果把他们也取回来，limit=20 的批次会被整批
// 空转（实测一部 137 位 cast 的片子只有 9 位有头像地址）。
func TestListMediaCastPersonsSkipsPersonsWithoutProfileURL(t *testing.T) {
	db := newPersonRepoTestDB(t)
	repo := New(db)

	persons := []model.Person{
		{ID: "p-with-url", Name: "有地址", Source: model.PersonSourceTMDB, TMDBPersonID: 101, ProfileURL: "https://image.tmdb.org/t/p/w300/a.jpg"},
		{ID: "p-no-url", Name: "没有地址", Source: model.PersonSourceLocal, TMDBPersonID: 102},
	}
	for i := range persons {
		if err := db.Create(&persons[i]).Error; err != nil {
			t.Fatalf("create person: %v", err)
		}
	}
	relations := []model.MediaPerson{
		{ID: "rel-1", MediaID: "m-1", PersonID: "p-no-url", Kind: model.MediaPersonKindCast, Order: 0},
		{ID: "rel-2", MediaID: "m-1", PersonID: "p-with-url", Kind: model.MediaPersonKindCast, Order: 1},
		{ID: "rel-3", MediaID: "m-1", PersonID: "p-with-url", Kind: model.MediaPersonKindCrew, Job: "Director"},
	}
	for i := range relations {
		if err := db.Create(&relations[i]).Error; err != nil {
			t.Fatalf("create relation: %v", err)
		}
	}

	rows, err := repo.Person.ListMediaCastPersons(context.Background(), "m-1", 1)
	if err != nil {
		t.Fatalf("ListMediaCastPersons: %v", err)
	}
	if len(rows) != 1 {
		t.Fatalf("返回 %d 行，want 1（crew 与无 URL 的 cast 都应被排除）", len(rows))
	}
	if rows[0].ID != "p-with-url" {
		t.Fatalf("返回 %q，want p-with-url", rows[0].ID)
	}
	// 列名不能互相覆盖：media_people 也有 id / tmdb_person_id / created_at。
	if rows[0].Name != "有地址" {
		t.Fatalf("Name = %q，说明 JOIN 后列被关系行覆盖", rows[0].Name)
	}
}
