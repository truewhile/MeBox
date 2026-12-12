package service

import (
	"testing"

	"github.com/truewhile/MeBox/internal/model"
)

// TestEmbyListAndCountsIgnoreNonPrimaryParts 守住 Web/Emby 口径一致：
// cd2/Part2 仍可按 id 播放，但不能作为独立卡片出现，也不能计入 TotalRecordCount。
func TestEmbyListAndCountsIgnoreNonPrimaryParts(t *testing.T) {
	svc := newTestEmbyService(t)
	lib := model.Library{Name: "电影", Path: "/media/movies", Type: "movie", Enabled: true}
	if err := svc.repo.Library.Create(t.Context(), &lib); err != nil {
		t.Fatalf("create library: %v", err)
	}
	rows := []model.Media{
		{Base: model.Base{ID: "movie-main"}, LibraryID: lib.ID, Title: "Movie", Path: "/media/movies/Movie.mkv", PartGroup: "movie", PartIndex: 1, IsPrimary: true},
		{Base: model.Base{ID: "movie-cd2"}, LibraryID: lib.ID, Title: "Movie", Path: "/media/movies/Movie-cd2.mkv", PartGroup: "movie", PartIndex: 2, IsPrimary: false},
	}
	for i := range rows {
		if err := svc.repo.DB.Create(&rows[i]).Error; err != nil {
			t.Fatalf("create media: %v", err)
		}
	}
	// IsPrimary 的 GORM default:true 会把零值 false 写成库默认值；测试里显式
	// 用列更新把分段置为非主段，模拟扫描收尾 ApplyPartUpdates 的结果。
	if err := svc.repo.DB.Model(&model.Media{}).Where("id = ?", "movie-cd2").UpdateColumn("is_primary", false).Error; err != nil {
		t.Fatalf("mark cd2 non-primary: %v", err)
	}
	if err := svc.repo.DB.Model(&model.Media{}).Where("id = ?", "part2").UpdateColumn("is_primary", false).Error; err != nil {
		t.Fatalf("mark part2 non-primary: %v", err)
	}

	out, err := svc.Items(t.Context(), ItemsParams{ParentID: lib.ID, IncludeItemTypes: []string{"Movie"}, Limit: 50})
	if err != nil {
		t.Fatalf("items: %v", err)
	}
	items, _ := out["Items"].([]map[string]any)
	if len(items) != 1 || items[0]["Id"] != "movie-main" {
		t.Fatalf("items = %#v, want only movie-main", items)
	}
	if total, _ := out["TotalRecordCount"].(int64); total != 1 {
		t.Fatalf("total = %v, want 1", out["TotalRecordCount"])
	}

	counts, err := svc.ItemCounts(t.Context(), "")
	if err != nil {
		t.Fatalf("counts: %v", err)
	}
	if got := counts["MovieCount"]; got != int64(1) {
		t.Fatalf("MovieCount = %v, want 1", got)
	}
	if got := counts["ItemCount"]; got != int64(1) {
		t.Fatalf("ItemCount = %v, want 1", got)
	}
}

// TestEmbyLatestIgnoresNonPrimaryParts 验证最新入库行不会先被分段占满窗口。
func TestEmbyLatestIgnoresNonPrimaryParts(t *testing.T) {
	svc := newTestEmbyService(t)
	lib := model.Library{Name: "电影", Path: "/media/movies", Type: "movie", Enabled: true}
	if err := svc.repo.Library.Create(t.Context(), &lib); err != nil {
		t.Fatalf("create library: %v", err)
	}
	rows := []model.Media{
		{Base: model.Base{ID: "main"}, LibraryID: lib.ID, Title: "Movie", Path: "/media/movies/Movie.mkv", PartGroup: "movie", PartIndex: 1, IsPrimary: true},
		{Base: model.Base{ID: "part2"}, LibraryID: lib.ID, Title: "Movie", Path: "/media/movies/Movie-part2.mkv", PartGroup: "movie", PartIndex: 2, IsPrimary: false},
	}
	for i := range rows {
		if err := svc.repo.DB.Create(&rows[i]).Error; err != nil {
			t.Fatalf("create media: %v", err)
		}
	}
	// IsPrimary 的 GORM default:true 会把零值 false 写成库默认值；测试里显式
	// 用列更新把分段置为非主段，模拟扫描收尾 ApplyPartUpdates 的结果。
	if err := svc.repo.DB.Model(&model.Media{}).Where("id = ?", "movie-cd2").UpdateColumn("is_primary", false).Error; err != nil {
		t.Fatalf("mark cd2 non-primary: %v", err)
	}
	if err := svc.repo.DB.Model(&model.Media{}).Where("id = ?", "part2").UpdateColumn("is_primary", false).Error; err != nil {
		t.Fatalf("mark part2 non-primary: %v", err)
	}
	items, err := svc.LatestItems(t.Context(), "", lib.ID, 10)
	if err != nil {
		t.Fatalf("latest: %v", err)
	}
	if len(items) != 1 || items[0]["Id"] != "main" {
		t.Fatalf("latest = %#v, want only main", items)
	}
}
