package service

import (
	"os"
	"path/filepath"
	"strings"
	"testing"

	"github.com/truewhile/MeBox/internal/model"
	"github.com/truewhile/MeBox/internal/repository"
)

// TestSplitMediaPartName 覆盖需求里点名的几种分段写法。
func TestSplitMediaPartName(t *testing.T) {
	cases := []struct {
		name      string
		wantBase  string
		wantIndex int
	}{
		{"SHOW-1001-cd2.strm", "SHOW-1001", 2},
		{"SHOW-1001-CD2.strm", "SHOW-1001", 2},
		{"Movie-cd-2.mkv", "Movie", 2},
		{"Movie-disc3.mkv", "Movie", 3},
		{"Movie-part2.mkv", "Movie", 2},
		{"Show - Part 2.mkv", "Show", 2},
		{"Movie-pt2.avi", "Movie", 2},
		{"Movie.vol.3.mkv", "Movie", 3},
		// 没有分段后缀：段号按 1 处理，base 只去掉扩展名。
		{"Movie.mkv", "Movie", 1},
		{"Movie 2019 1080p.mkv", "Movie 2019 1080p", 1},
		// 只有后缀没有主体：不成组，回退成原名。
		{"cd2.mkv", "cd2", 1},
		// 带点的主名不能被吃掉：只剥尾部的 .cd2。
		{"Movie.2019.cd2.mkv", "Movie.2019", 2},
	}
	for _, tc := range cases {
		base, index := SplitMediaPartName(tc.name)
		if base != tc.wantBase || index != tc.wantIndex {
			t.Errorf("SplitMediaPartName(%q) = (%q, %d), want (%q, %d)", tc.name, base, index, tc.wantBase, tc.wantIndex)
		}
	}
}

// TestComputeMediaPartUpdatesPicksLowestIndexAsPrimary 是归组规则的单元测试：
// 主文件 + cd2 + cd3 → 1 个 primary + 2 个非 primary，且同一组键。
func TestComputeMediaPartUpdatesPicksLowestIndexAsPrimary(t *testing.T) {
	lib := &model.Library{Base: model.Base{ID: "lib-1"}, Path: "/media/movies"}
	rows := []repository.MediaPartRow{
		{ID: "m-main", Path: filepath.FromSlash("/media/movies/SHOW-1001/SHOW-1001.strm"), RelativePath: filepath.FromSlash("SHOW-1001/SHOW-1001.strm")},
		{ID: "m-cd2", Path: filepath.FromSlash("/media/movies/SHOW-1001/SHOW-1001-cd2.strm"), RelativePath: filepath.FromSlash("SHOW-1001/SHOW-1001-cd2.strm")},
		{ID: "m-cd3", Path: filepath.FromSlash("/media/movies/SHOW-1001/SHOW-1001-cd3.strm"), RelativePath: filepath.FromSlash("SHOW-1001/SHOW-1001-cd3.strm")},
		{ID: "m-other", Path: filepath.FromSlash("/media/movies/Other/Other.strm"), RelativePath: filepath.FromSlash("Other/Other.strm")},
	}

	updates := ComputeMediaPartUpdates(lib, rows)
	byID := make(map[string]repository.MediaPartUpdate, len(updates))
	for _, update := range updates {
		byID[update.ID] = update
	}
	if len(byID) != 4 {
		t.Fatalf("updates = %d, want 4 (每一行都要拿到组键/段号)", len(byID))
	}
	main := byID["m-main"]
	wantGroup := "show-1001/show-1001"
	if main.PartGroup != wantGroup {
		t.Fatalf("main part group = %q, want %q", main.PartGroup, wantGroup)
	}
	if !main.IsPrimary || main.PartIndex != 1 {
		t.Fatalf("main = %#v, want primary index 1", main)
	}
	for _, id := range []string{"m-cd2", "m-cd3"} {
		update := byID[id]
		if update.PartGroup != wantGroup {
			t.Fatalf("%s part group = %q, want %q", id, update.PartGroup, wantGroup)
		}
		if update.IsPrimary {
			t.Fatalf("%s must not be primary", id)
		}
	}
	if byID["m-cd2"].PartIndex != 2 || byID["m-cd3"].PartIndex != 3 {
		t.Fatalf("segment indexes = %d/%d, want 2/3", byID["m-cd2"].PartIndex, byID["m-cd3"].PartIndex)
	}
	if !byID["m-other"].IsPrimary {
		t.Fatal("独立条目必须是 primary，否则会被列表隐藏")
	}

	// 幂等：字段已经正确时不再产生写操作（每次扫描都写全库会放大写放大）。
	if again := ComputeMediaPartUpdates(lib, partRowsFromUpdates(rows, updates)); len(again) != 0 {
		t.Fatalf("second pass produced %d updates, want none", len(again))
	}
}

// TestComputeMediaPartUpdatesKeepsOrphanSegmentVisible 覆盖「只有 cd2、没有主文件」
// 的情况：段号最小的那条必须当主段，否则这部片会从库里消失。
func TestComputeMediaPartUpdatesKeepsOrphanSegmentVisible(t *testing.T) {
	lib := &model.Library{Base: model.Base{ID: "lib-1"}, Path: "/media/movies"}
	rows := []repository.MediaPartRow{
		{ID: "only-cd2", Path: filepath.FromSlash("/media/movies/Movie-cd2.mkv"), RelativePath: filepath.FromSlash("Movie-cd2.mkv")},
	}
	updates := ComputeMediaPartUpdates(lib, rows)
	if len(updates) != 1 {
		t.Fatalf("updates = %d, want 1", len(updates))
	}
	if !updates[0].IsPrimary {
		t.Fatalf("orphan segment must stay visible: %#v", updates[0])
	}
}

// TestComputeMediaPartUpdatesSplitsSameNameSequels 守住同名续集保护：
// 文件名都叫 "... Part 1/Part 2"，但 TMDb id 不同，不能被合并成同一部片的分段。
func TestComputeMediaPartUpdatesSplitsSameNameSequels(t *testing.T) {
	lib := &model.Library{Base: model.Base{ID: "lib-1"}, Path: "/media/movies"}
	rows := []repository.MediaPartRow{
		{ID: "part-1", Path: filepath.FromSlash("/media/movies/Harry Potter and the Deathly Hallows Part 1.mkv"), RelativePath: filepath.FromSlash("Harry Potter and the Deathly Hallows Part 1.mkv"), Year: 2010, TMDbID: 767},
		{ID: "part-2", Path: filepath.FromSlash("/media/movies/Harry Potter and the Deathly Hallows Part 2.mkv"), RelativePath: filepath.FromSlash("Harry Potter and the Deathly Hallows Part 2.mkv"), Year: 2011, TMDbID: 12444},
	}
	updates := ComputeMediaPartUpdates(lib, rows)
	if len(updates) != 2 {
		t.Fatalf("updates = %d, want 2", len(updates))
	}
	for _, update := range updates {
		if update.PartGroup != "" {
			t.Fatalf("%s part group = %q, want empty (distinct movies)", update.ID, update.PartGroup)
		}
		if !update.IsPrimary {
			t.Fatalf("%s must stay primary", update.ID)
		}
	}
}

// TestComputeMediaPartUpdatesUsesYearWhenTMDbMissing 覆盖未刮削的两条续集：
// 没有 TMDb id 时，年份不一致同样不能归组。
func TestComputeMediaPartUpdatesUsesYearWhenTMDbMissing(t *testing.T) {
	lib := &model.Library{Base: model.Base{ID: "lib-1"}, Path: "/media/movies"}
	rows := []repository.MediaPartRow{
		{ID: "vol-1", Path: filepath.FromSlash("/media/movies/Kill Bill Vol. 1.mkv"), RelativePath: filepath.FromSlash("Kill Bill Vol. 1.mkv"), Year: 2003},
		{ID: "vol-2", Path: filepath.FromSlash("/media/movies/Kill Bill Vol. 2.mkv"), RelativePath: filepath.FromSlash("Kill Bill Vol. 2.mkv"), Year: 2004},
	}
	updates := ComputeMediaPartUpdates(lib, rows)
	if len(updates) != 2 {
		t.Fatalf("updates = %d, want 2", len(updates))
	}
	for _, update := range updates {
		if update.PartGroup != "" || !update.IsPrimary {
			t.Fatalf("%s = %#v, want separate primary row", update.ID, update)
		}
	}
}

// TestScanLibraryGroupsMediaParts 是入库链路的集成测试：主文件 + cd2 + cd3
// 落库后必须有 1 个 primary + 2 个非 primary，且三行同组。
func TestScanLibraryGroupsMediaParts(t *testing.T) {
	sc, repos := newScannerTestEnv(t)
	root := t.TempDir()
	lib := model.Library{Name: "Movies", Path: root, Type: "movie", Enabled: true}
	if err := repos.Library.Create(t.Context(), &lib); err != nil {
		t.Fatal(err)
	}
	dir := filepath.Join(root, "SHOW-1001")
	if err := os.MkdirAll(dir, 0o755); err != nil {
		t.Fatal(err)
	}
	for _, name := range []string{"SHOW-1001.strm", "SHOW-1001-cd2.strm", "SHOW-1001-cd3.strm"} {
		file := filepath.Join(dir, name)
		if err := os.WriteFile(file, []byte("http://example.invalid/"+name), 0o644); err != nil {
			t.Fatal(err)
		}
	}

	if _, err := sc.ScanLibrary(t.Context(), lib.ID); err != nil {
		t.Fatalf("scan: %v", err)
	}

	var rows []model.Media
	if err := repos.DB.Order("path asc").Find(&rows).Error; err != nil {
		t.Fatal(err)
	}
	if len(rows) != 3 {
		t.Fatalf("media rows = %d, want 3", len(rows))
	}
	group := rows[0].PartGroup
	if group == "" {
		t.Fatal("part group must not be empty after scan")
	}
	primary := 0
	indexes := make(map[int]bool, len(rows))
	for _, row := range rows {
		if row.PartGroup != group {
			t.Fatalf("row %q group = %q, want %q", row.Path, row.PartGroup, group)
		}
		if row.IsPrimary {
			primary++
			if row.PartIndex != 1 {
				t.Fatalf("primary row index = %d, want 1", row.PartIndex)
			}
		}
		indexes[row.PartIndex] = true
	}
	if primary != 1 {
		t.Fatalf("primary rows = %d, want 1", primary)
	}
	if !indexes[1] || !indexes[2] || !indexes[3] {
		t.Fatalf("part indexes = %v, want 1/2/3", indexes)
	}
	if !strings.EqualFold(group, "show-1001/show-1001") {
		t.Fatalf("group = %q, want show-1001/show-1001", group)
	}

	// 列表/计数口径：只认主段。
	counts, err := repos.Media.CountByLibraries(t.Context(), []string{lib.ID}, repository.MediaQueryFilter{IncludeNSFW: true})
	if err != nil {
		t.Fatal(err)
	}
	if counts[lib.ID] != 1 {
		t.Fatalf("library total = %d, want 1 (分段不计入条目数)", counts[lib.ID])
	}
	visible, total, err := repos.Media.ListByLibrariesFiltered(t.Context(), []string{lib.ID}, 0, 50, repository.MediaQueryFilter{IncludeNSFW: true, PrimaryOnly: true})
	if err != nil {
		t.Fatal(err)
	}
	if len(visible) != 1 || total != 1 {
		t.Fatalf("primary list = %d/%d, want 1/1", len(visible), total)
	}

	parts, err := NewMediaService(nil, nil, repos).MediaParts(t.Context(), &rows[0])
	if err != nil {
		t.Fatal(err)
	}
	if len(parts) != 3 {
		t.Fatalf("parts = %d, want 3", len(parts))
	}
}

// partRowsFromUpdates 把第一次计算的结果套回行，用于验证幂等。
func partRowsFromUpdates(rows []repository.MediaPartRow, updates []repository.MediaPartUpdate) []repository.MediaPartRow {
	byID := make(map[string]repository.MediaPartUpdate, len(updates))
	for _, update := range updates {
		byID[update.ID] = update
	}
	out := make([]repository.MediaPartRow, len(rows))
	copy(out, rows)
	for i := range out {
		if update, ok := byID[out[i].ID]; ok {
			out[i].PartGroup = update.PartGroup
			out[i].PartIndex = update.PartIndex
			out[i].IsPrimary = update.IsPrimary
		}
	}
	return out
}
