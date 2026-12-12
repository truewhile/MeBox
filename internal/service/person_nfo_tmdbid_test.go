package service

// 本文件锁定「NFO <actor> 里的 <tmdbid> / <thumb> 要用起来」：
// 解析阶段不丢字段，入库阶段把人员行认领到 TMDb 身份并写入头像；
// id 冲突或认领失败时保留原绑定，退化为按姓名的本地行。

import (
	"context"
	"testing"

	"go.uber.org/zap"

	"github.com/truewhile/MeBox/internal/config"
	"github.com/truewhile/MeBox/internal/model"
)

const actorTMDbIDNFO = `<?xml version="1.0" encoding="UTF-8"?>
<movie>
	<title>解析测试</title>
	<year>2020</year>
	<actor>
		<name>张三</name>
		<role>李四</role>
		<order>0</order>
		<tmdbid>12345</tmdbid>
		<thumb>https://image.tmdb.org/t/p/w500/zhang.jpg</thumb>
	</actor>
	<actor>
		<name>王五</name>
		<role>赵六</role>
	</actor>
</movie>`

// TestNFOParsesActorTMDbIDAndThumb 覆盖解析：<tmdbid> / <thumb> 必须落到 nfoActor，
// 并跟着 metadataFromDoc 传到入库那一步；没有这两项的老 NFO 保持零值。
func TestNFOParsesActorTMDbIDAndThumb(t *testing.T) {
	doc, _, err := decodePartialNFO([]byte(actorTMDbIDNFO))
	if err != nil {
		t.Fatalf("decode nfo: %v", err)
	}
	if len(doc.Actors) != 2 {
		t.Fatalf("actors = %d, want 2", len(doc.Actors))
	}
	first := doc.Actors[0]
	if int64(first.TMDbID) != 12345 {
		t.Fatalf("actors[0].TMDbID = %d, want 12345", first.TMDbID)
	}
	if first.Thumb != "https://image.tmdb.org/t/p/w500/zhang.jpg" {
		t.Fatalf("actors[0].Thumb = %q, want 完整 TMDb 地址", first.Thumb)
	}
	second := doc.Actors[1]
	if second.TMDbID != 0 || second.Thumb != "" {
		t.Fatalf("actors[1] = %#v, want 零值（NFO 没写这两项）", second)
	}

	meta := metadataFromDoc(doc, "", false)
	if meta == nil || len(meta.Actors) != 2 {
		t.Fatalf("metadata 丢掉演员: %#v", meta)
	}
	if int64(meta.Actors[0].TMDbID) != 12345 || meta.Actors[0].Thumb == "" {
		t.Fatalf("metadataFromDoc 丢掉 TMDb id / 头像: %#v", meta.Actors[0])
	}
}

// TestSyncLocalPeopleAdoptsActorTMDbID 覆盖认领：NFO 带 <tmdbid> + <thumb> 时，
// 人员行绑到该 id（tmdb_person_id 非空）、头像取 <thumb>，关系行同样带上 id。
func TestSyncLocalPeopleAdoptsActorTMDbID(t *testing.T) {
	svc, db := newLocalPeopleFixture(t)
	const thumb = "https://image.tmdb.org/t/p/w500/zhang.jpg"

	res, err := svc.SyncLocalPeople(context.Background(), "m-1", []nfoActor{
		{Name: "张三", Role: "李四", TMDbID: 12345, Thumb: thumb},
	})
	if err != nil {
		t.Fatalf("sync local people: %v", err)
	}
	if res.Cast != 1 {
		t.Fatalf("cast = %d, want 1", res.Cast)
	}

	var person model.Person
	if err := db.Where("name = ?", "张三").First(&person).Error; err != nil {
		t.Fatalf("load person: %v", err)
	}
	if person.TMDBPersonID != 12345 {
		t.Fatalf("tmdb_person_id = %d, want 12345（NFO 的 <tmdbid> 必须认领进来）", person.TMDBPersonID)
	}
	if person.ProfileURL != thumb {
		t.Fatalf("profile_url = %q, want %q（头像来自 <thumb>）", person.ProfileURL, thumb)
	}
	if got := countRows(t, db, &model.Person{}); got != 1 {
		t.Fatalf("persons = %d, want 1（按名字命中就复用，不新建第二行）", got)
	}

	rel := loadCastRelation(t, db, "m-1")
	if rel.PersonID != person.ID || rel.TMDBPersonID != 12345 {
		t.Fatalf("关系行 = %#v, want person=%s tmdb=12345", rel, person.ID)
	}

	// 同一份 NFO 重跑：幂等，且不会重复认领 / 重复建行。
	if _, err := svc.SyncLocalPeople(context.Background(), "m-1", []nfoActor{
		{Name: "张三", Role: "李四", TMDbID: 12345, Thumb: thumb},
	}); err != nil {
		t.Fatalf("sync local people #2: %v", err)
	}
	if got := countRows(t, db, &model.Person{}); got != 1 {
		t.Fatalf("persons = %d, want 1（重扫幂等）", got)
	}
}

// TestSyncLocalPeopleRelativeThumbUsesTMDbPrefix 覆盖相对路径头像：
// <thumb> 写成 /abc.jpg（TMDb profile path）时按仓库既有规则拼图片前缀。
func TestSyncLocalPeopleRelativeThumbUsesTMDbPrefix(t *testing.T) {
	svc, db := newLocalPeopleFixture(t)
	// 只有拼前缀需要 provider；这里给一个带图片前缀的实例。
	// 同时给一个反代地址，避免 NewTMDbProvider 去启用 IP 钉选。
	svc.tmdb = NewTMDbProvider(&config.Config{Secrets: config.SecretsConfig{
		TMDbAPIProxy:   "https://tmdb.example/3",
		TMDbImageProxy: "https://image.example/t/p",
	}}, zap.NewNop(), nil)

	if _, err := svc.SyncLocalPeople(context.Background(), "m-1", []nfoActor{
		{Name: "张三", Role: "李四", TMDbID: 12345, Thumb: "/abc.jpg"},
	}); err != nil {
		t.Fatalf("sync local people: %v", err)
	}

	var person model.Person
	if err := db.Where("name = ?", "张三").First(&person).Error; err != nil {
		t.Fatalf("load person: %v", err)
	}
	if person.ProfileURL != "https://image.example/t/p/w300/abc.jpg" {
		t.Fatalf("profile_url = %q, want 拼上 TMDb 图片前缀", person.ProfileURL)
	}
}

// TestSyncLocalPeopleWithoutTMDbIDKeepsLocalRow 覆盖无 <tmdbid> 的老行为：
// 仍然建 source='local'、tmdb_person_id 为空的人员行（与改动前完全一致）。
func TestSyncLocalPeopleWithoutTMDbIDKeepsLocalRow(t *testing.T) {
	svc, db := newLocalPeopleFixture(t)

	if _, err := svc.SyncLocalPeople(context.Background(), "m-1", []nfoActor{
		{Name: "王五", Role: "赵六", Thumb: "https://image.tmdb.org/t/p/w500/wang.jpg"},
	}); err != nil {
		t.Fatalf("sync local people: %v", err)
	}

	var person model.Person
	if err := db.Where("name = ?", "王五").First(&person).Error; err != nil {
		t.Fatalf("load person: %v", err)
	}
	if person.Source != model.PersonSourceLocal {
		t.Fatalf("source = %q, want %q", person.Source, model.PersonSourceLocal)
	}
	if person.TMDBPersonID != 0 {
		t.Fatalf("tmdb_person_id = %d, want 0", person.TMDBPersonID)
	}
	if person.ProfileURL != "" {
		t.Fatalf("profile_url = %q, want 空（没有 <tmdbid> 就不认领，头像交给 TMDb 详情补全）", person.ProfileURL)
	}
}

// TestSyncLocalPeopleTMDbIDConflictKeepsExistingBinding 覆盖冲突：目标 id 已被
// 别的行占用、或同名行已绑到别的 id 时，不覆盖既有绑定，也不报错中断。
func TestSyncLocalPeopleTMDbIDConflictKeepsExistingBinding(t *testing.T) {
	t.Run("同名行已绑其他id", func(t *testing.T) {
		svc, db := newLocalPeopleFixture(t)
		existing, err := svc.repo.UpsertPerson(context.Background(), &model.Person{
			Name: "张三", TMDBPersonID: 999, Source: model.PersonSourceTMDB,
		})
		if err != nil {
			t.Fatalf("seed person: %v", err)
		}

		res, err := svc.SyncLocalPeople(context.Background(), "m-1", []nfoActor{
			{Name: "张三", Role: "李四", TMDbID: 12345, Thumb: "https://image.tmdb.org/t/p/w500/zhang.jpg"},
		})
		if err != nil {
			t.Fatalf("冲突不该中断整批: %v", err)
		}
		if res.Cast != 1 {
			t.Fatalf("cast = %d, want 1", res.Cast)
		}

		var person model.Person
		if err := db.Where("name = ?", "张三").First(&person).Error; err != nil {
			t.Fatalf("load person: %v", err)
		}
		if person.TMDBPersonID != 999 {
			t.Fatalf("tmdb_person_id = %d, want 999（不许覆盖已有绑定）", person.TMDBPersonID)
		}
		if person.ID != existing.ID {
			t.Fatalf("人员行被替换：%s -> %s", existing.ID, person.ID)
		}
		rel := loadCastRelation(t, db, "m-1")
		if rel.PersonID != existing.ID {
			t.Fatalf("关系行指向 %s, want %s", rel.PersonID, existing.ID)
		}
		if got := countRows(t, db, &model.Person{}); got != 1 {
			t.Fatalf("persons = %d, want 1（不许为冲突 id 另建行）", got)
		}
	})

	t.Run("目标id已被别人占用", func(t *testing.T) {
		svc, db := newLocalPeopleFixture(t)
		owner, err := svc.repo.UpsertPerson(context.Background(), &model.Person{
			Name: "别人", TMDBPersonID: 12345, Source: model.PersonSourceTMDB,
		})
		if err != nil {
			t.Fatalf("seed owner: %v", err)
		}

		if _, err := svc.SyncLocalPeople(context.Background(), "m-1", []nfoActor{
			{Name: "张三", Role: "李四", TMDbID: 12345, Thumb: "https://image.tmdb.org/t/p/w500/zhang.jpg"},
		}); err != nil {
			t.Fatalf("冲突不该中断整批: %v", err)
		}

		// 目标 id 的行不许被改名 / 改头像，关系必须挂到那一行上。
		var stored model.Person
		if err := db.Where("tmdb_person_id = ?", 12345).First(&stored).Error; err != nil {
			t.Fatalf("load owner: %v", err)
		}
		if stored.ID != owner.ID || stored.Name != "别人" || stored.ProfileURL != "" {
			t.Fatalf("占用行被覆盖: %#v", stored)
		}
		rel := loadCastRelation(t, db, "m-1")
		if rel.PersonID != owner.ID {
			t.Fatalf("关系行指向 %s, want %s", rel.PersonID, owner.ID)
		}
	})
}
