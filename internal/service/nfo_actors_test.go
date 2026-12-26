package service

import (
	"os"
	"path/filepath"
	"strings"
	"testing"

	"gorm.io/gorm"

	"github.com/truewhile/MeBox/internal/model"
)

// nfoActorFixture 造一部电影 + 两位 cast（一位有头像、一位没有）+ 一条 crew
// （crew 不许出现在 <actor> 里），返回落库后的媒体与两个人员。
func nfoActorFixture(t *testing.T, db *gorm.DB) (media model.Media, withThumb, noThumb model.Person) {
	t.Helper()

	media = model.Media{
		Base:  model.Base{ID: "media-nfo-actors"},
		Title: "带演员的片",
		Year:  2026,
		Path:  filepath.Join(t.TempDir(), "带演员的片.mkv"),
	}
	if err := os.WriteFile(media.Path, []byte("media"), 0o644); err != nil {
		t.Fatal(err)
	}
	if err := db.Create(&media).Error; err != nil {
		t.Fatal(err)
	}

	withThumb = model.Person{
		ID:           "person-nfo-thumb",
		Name:         "李诗萌",
		Source:       model.PersonSourceTMDB,
		TMDBPersonID: 2001,
		ProfileURL:   "https://image.example/t/p/w300/li.jpg",
	}
	noThumb = model.Person{
		ID:           "person-nfo-nothumb",
		Name:         "沈念如",
		Source:       model.PersonSourceTMDB,
		TMDBPersonID: 2002,
	}
	for _, p := range []*model.Person{&withThumb, &noThumb} {
		if err := db.Create(p).Error; err != nil {
			t.Fatal(err)
		}
	}

	// billing_order 故意反着插：验证排序真的按 billing_order，不是插入顺序。
	rows := []model.MediaPerson{
		{ID: "rel-nfo-support", MediaID: media.ID, PersonID: noThumb.ID, Kind: model.MediaPersonKindCast, Role: "配角", Order: 1},
		{ID: "rel-nfo-lead", MediaID: media.ID, PersonID: withThumb.ID, Kind: model.MediaPersonKindCast, Role: "主角", Order: 0},
		{ID: "rel-nfo-crew", MediaID: media.ID, PersonID: noThumb.ID, Kind: model.MediaPersonKindCrew, Job: "Director"},
	}
	for i := range rows {
		if err := db.Create(&rows[i]).Error; err != nil {
			t.Fatal(err)
		}
	}

	return media, withThumb, noThumb
}

// 有 cast 时：按 billing_order 升序、只取 cast、写出 <actor> 与姓名；
// 没有 profile_url 的演员不许输出空的 <thumb></thumb>。
func TestWriteMediaNFOWithActorsIncludesCast(t *testing.T) {
	db := newServiceTestDB(t)
	media, withThumb, noThumb := nfoActorFixture(t, db)

	actors := loadNFOActors(t.Context(), db, media.ID)
	if len(actors) != 2 {
		t.Fatalf("loadNFOActors = %d 条，want 2（crew 不该算进来）", len(actors))
	}
	if actors[0].Name != withThumb.Name {
		t.Fatalf("第一位 = %q，want %q（billing_order 升序）", actors[0].Name, withThumb.Name)
	}
	if actors[1].Name != noThumb.Name {
		t.Fatalf("第二位 = %q，want %q", actors[1].Name, noThumb.Name)
	}

	path, err := WriteMediaNFOWithActors(&media, actors)
	if err != nil {
		t.Fatal(err)
	}
	raw, err := os.ReadFile(path)
	if err != nil {
		t.Fatal(err)
	}
	xmlText := string(raw)

	if got := strings.Count(xmlText, "<actor>"); got != 2 {
		t.Fatalf("<actor> 数量 = %d，want 2；生成内容：\n%s", got, xmlText)
	}
	for _, name := range []string{withThumb.Name, noThumb.Name} {
		if !strings.Contains(xmlText, "<name>"+name+"</name>") {
			t.Fatalf("缺少演员 %s；生成内容：\n%s", name, xmlText)
		}
	}
	if !strings.Contains(xmlText, "<thumb>"+withThumb.ProfileURL+"</thumb>") {
		t.Fatalf("有头像的演员没写 profile_url；生成内容：\n%s", xmlText)
	}
	if strings.Contains(xmlText, "<thumb></thumb>") || strings.Contains(xmlText, "<thumb/>") {
		t.Fatalf("没有头像的演员输出了空 <thumb>；生成内容：\n%s", xmlText)
	}
	if strings.Contains(xmlText, "<role></role>") || strings.Contains(xmlText, "<tmdbid>0</tmdbid>") {
		t.Fatalf("输出了空 role / 0 tmdbid；生成内容：\n%s", xmlText)
	}
}

// 没有 cast 时：一个 <actor> 都不写，旧入口 WriteMediaNFO 行为保持一致。
func TestWriteMediaNFOWithoutActorsOmitsActorTags(t *testing.T) {
	db := newServiceTestDB(t)
	media := model.Media{
		Base:  model.Base{ID: "media-nfo-no-actors"},
		Title: "没有演职员的片",
		Path:  filepath.Join(t.TempDir(), "没有演职员的片.mkv"),
	}
	if err := os.WriteFile(media.Path, []byte("media"), 0o644); err != nil {
		t.Fatal(err)
	}
	if err := db.Create(&media).Error; err != nil {
		t.Fatal(err)
	}

	if actors := loadNFOActors(t.Context(), db, media.ID); len(actors) != 0 {
		t.Fatalf("loadNFOActors = %d 条，want 0", len(actors))
	}

	path, err := WriteMediaNFOWithActors(&media, nil)
	if err != nil {
		t.Fatal(err)
	}
	raw, err := os.ReadFile(path)
	if err != nil {
		t.Fatal(err)
	}
	if strings.Contains(string(raw), "<actor") {
		t.Fatalf("空演员表却写出了 <actor>；生成内容：\n%s", string(raw))
	}

	// 旧入口仍在用：同一份文档，同样不许出现 <actor>。
	legacyPath, err := WriteMediaNFO(&media)
	if err != nil {
		t.Fatal(err)
	}
	legacyRaw, err := os.ReadFile(legacyPath)
	if err != nil {
		t.Fatal(err)
	}
	if strings.Contains(string(legacyRaw), "<actor") {
		t.Fatalf("WriteMediaNFO 写出了 <actor>；生成内容：\n%s", string(legacyRaw))
	}
}
