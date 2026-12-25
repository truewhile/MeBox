package service

import (
	"testing"

	"github.com/truewhile/MeBox/internal/model"
)

// TestEmbyItemsOmitsMediaSourcesUnlessRequested 守住「列表不再无条件生成 MediaSources」。
//
// 这条用例是复核时补的：改动把「不传 Fields 也给片源」改成「点名才给」，
// 但原有两条用例是反过来改的（都补了 Fields=MediaSources 才通过），
// 等于把回归证据改掉了。这里同时验证两个方向：
//   - 不传 Fields  → Items 里没有 MediaSources
//   - 点名要       → Items 里有，且指向自己的片源
func TestEmbyItemsOmitsMediaSourcesUnlessRequested(t *testing.T) {
	svc := newTestEmbyService(t)
	ctx := t.Context()

	lib := model.Library{Name: "电影", Path: `/media/movies`, Type: "movie", Enabled: true}
	if err := svc.repo.Library.Create(ctx, &lib); err != nil {
		t.Fatalf("create library: %v", err)
	}
	row := model.Media{
		Base:      model.Base{ID: "ms-media-1"},
		LibraryID: lib.ID,
		Title:     "示例片",
		Path:      `/media/movies/sample.mkv`,
		Container: "mkv",
	}
	if err := svc.repo.DB.Create(&row).Error; err != nil {
		t.Fatalf("create media: %v", err)
	}

	plain, err := svc.Items(ctx, ItemsParams{
		ParentID:  lib.ID,
		Recursive: true,
		Limit:     10,
	})
	if err != nil {
		t.Fatalf("Items without Fields: %v", err)
	}
	plainItems, _ := plain["Items"].([]map[string]any)
	if len(plainItems) != 1 {
		t.Fatalf("items = %d, want 1", len(plainItems))
	}
	if _, ok := plainItems[0]["MediaSources"]; ok {
		t.Fatalf("未点名 MediaSources，响应里却带了：%#v", plainItems[0]["MediaSources"])
	}

	named, err := svc.Items(ctx, ItemsParams{
		ParentID:  lib.ID,
		Recursive: true,
		Limit:     10,
		Fields:    []string{"MediaSources"},
	})
	if err != nil {
		t.Fatalf("Items with Fields: %v", err)
	}
	namedItems, _ := named["Items"].([]map[string]any)
	if len(namedItems) != 1 {
		t.Fatalf("items = %d, want 1", len(namedItems))
	}
	sources, ok := namedItems[0]["MediaSources"].([]map[string]any)
	if !ok || len(sources) != 1 {
		t.Fatalf("点名 MediaSources 后应当有 1 个片源，实际 %#v", namedItems[0]["MediaSources"])
	}
	if id, _ := sources[0]["Id"].(string); id != "ms-media-1" {
		t.Fatalf("片源 Id = %q，应当等于条目 Id", id)
	}
}

// TestShouldCollapseMediaVersionsTypes 守住折叠开关对 IncludeItemTypes 的判定。
//
// 背景：原来只要参数里出现 Series 就整段不折叠，导致
// IncludeItemTypes=Movie,Series,Audio,Video 这类混合请求退化成按行数分页
// （大库每页 0.5 秒），而单一 Movie 请求走折叠只要几毫秒，两个客户端口径也不一致。
// 现在只有「纯 Series / 任何含 Season」才不折叠。
func TestShouldCollapseMediaVersionsTypes(t *testing.T) {
	svc := newTestEmbyService(t)
	ctx := t.Context()

	cases := []struct {
		name  string
		types []string
		want  bool
	}{
		{"含 Season 一律不折叠", []string{"Season"}, false},
		{"纯 Series 不折叠", []string{"Series"}, false},
		{"Episode + Series 不折叠", []string{"Episode", "Series"}, false},
		{"混合类型照常折叠", []string{"Movie", "Series", "Audio", "Video"}, true},
		{"只有 Movie 折叠", []string{"Movie"}, true},
		{"只有 Episode 折叠", []string{"Episode"}, true},
		{"不传类型且无父库折叠", nil, true},
	}
	for _, c := range cases {
		got := svc.shouldCollapseMediaVersions(ctx, ItemsParams{IncludeItemTypes: c.types})
		if got != c.want {
			t.Fatalf("%s：shouldCollapseMediaVersions(%v) = %v，期望 %v", c.name, c.types, got, c.want)
		}
	}
}
