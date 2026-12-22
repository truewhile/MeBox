package service

import (
	"fmt"
	"testing"
	"time"

	"github.com/truewhile/MeBox/internal/model"
)

// 折叠分页回归测试。
//
// 场景：同一部片在库里有多份（1080p / 2160p），Emby 列表要把它们合成一张
// 卡片（多 MediaSources）。此时「未折叠的行数」与「客户端看到的卡片数」不
// 相等，分页若按行数算窗口，深翻就会取不满一页、甚至整页为空。
//
// 夹具按线上同一量级构造：pagingFixtureCards 张卡片 + pagingFixtureDupCards
// 张卡片各多一份版本，折叠率 ≈ 1.33（线上 4201 行 / 3055 张卡 = 1.375）。
const (
	pagingFixtureCards    = 1000
	pagingFixtureDupCards = 333
)

// seedEmbyPagingFixture 建一个有折叠内容的电影库，返回库 ID。
func seedEmbyPagingFixture(t *testing.T, svc *EmbyService) string {
	t.Helper()
	lib := model.Library{Name: "Fixture Movies", Path: "/media/fixture/movies", Type: "movie", Enabled: true}
	if err := svc.repo.Library.Create(t.Context(), &lib); err != nil {
		t.Fatalf("create library: %v", err)
	}
	base := time.Date(2020, 1, 1, 0, 0, 0, 0, time.UTC)
	rows := make([]model.Media, 0, pagingFixtureCards+pagingFixtureDupCards)
	for i := 0; i < pagingFixtureCards; i++ {
		title := fmt.Sprintf("Fixture Movie %04d", i+1)
		release := base.AddDate(0, 0, i).Format("2006-01-02")
		rows = append(rows, model.Media{
			Base:        model.Base{ID: fmt.Sprintf("fixture-%04d-1080", i+1), CreatedAt: base.Add(time.Duration(i) * time.Minute)},
			LibraryID:   lib.ID,
			Title:       title,
			Path:        fmt.Sprintf("/media/fixture/movies/%04d.1080p.mkv", i+1),
			Year:        1990 + i%30,
			ReleaseDate: release,
			Width:       1920,
			SizeBytes:   1000,
		})
		if i < pagingFixtureDupCards {
			rows = append(rows, model.Media{
				Base:        model.Base{ID: fmt.Sprintf("fixture-%04d-2160", i+1), CreatedAt: base.Add(time.Duration(i)*time.Minute + time.Second)},
				LibraryID:   lib.ID,
				Title:       title,
				Path:        fmt.Sprintf("/media/fixture/movies/%04d.2160p.mkv", i+1),
				Year:        1990 + i%30,
				ReleaseDate: release,
				Width:       3840,
				SizeBytes:   2000,
			})
		}
	}
	if err := svc.repo.DB.CreateInBatches(rows, 200).Error; err != nil {
		t.Fatalf("create media: %v", err)
	}
	return lib.ID
}

func embyPagingPage(t *testing.T, svc *EmbyService, libraryID string, start, limit int) ([]map[string]any, int64) {
	t.Helper()
	out, err := svc.Items(t.Context(), ItemsParams{
		ParentID:   libraryID,
		Recursive:  true,
		Limit:      limit,
		StartIndex: start,
	})
	if err != nil {
		t.Fatalf("items start=%d limit=%d: %v", start, limit, err)
	}
	items, _ := out["Items"].([]map[string]any)
	total, _ := out["TotalRecordCount"].(int64)
	return items, total
}

// TotalRecordCount 必须是折叠后的卡片数：客户端用它判断「还有没有下一页」，
// 报未折叠的行数会让最后一页之后的请求落在折叠区外，永远拿到空页。
func TestEmbyItemsPagingCollapsedTotalRecordCount(t *testing.T) {
	svc := newTestEmbyService(t)
	libID := seedEmbyPagingFixture(t, svc)

	items, total := embyPagingPage(t, svc, libID, 0, 20)
	if total != int64(pagingFixtureCards) {
		t.Fatalf("TotalRecordCount = %d, want %d (折叠后的卡片数，不是未折叠的 %d 行)",
			total, pagingFixtureCards, pagingFixtureCards+pagingFixtureDupCards)
	}
	if len(items) != 20 {
		t.Fatalf("first page returned %d items, want 20", len(items))
	}
}

// 深翻时折叠窗口必须跟着需求放大：固定窗口 StartIndex+4×Limit 行在折叠率
// 1.33 下只能撑到 StartIndex≈160，360 往后开始返回空页。
func TestEmbyItemsPagingDeepPageKeepsFullPage(t *testing.T) {
	svc := newTestEmbyService(t)
	libID := seedEmbyPagingFixture(t, svc)

	for _, start := range []int{0, 180, 360, 600, 980} {
		items, _ := embyPagingPage(t, svc, libID, start, 20)
		if len(items) != 20 {
			t.Fatalf("start=%d returned %d items, want 20", start, len(items))
		}
	}

	// 每页条数对了之后，总数也必须按折叠后的卡片口径报。
	if _, total := embyPagingPage(t, svc, libID, 0, 20); total != int64(pagingFixtureCards) {
		t.Fatalf("TotalRecordCount = %d, want %d", total, pagingFixtureCards)
	}

	// 越过末尾才是真的没有下一页。
	items, total := embyPagingPage(t, svc, libID, pagingFixtureCards, 20)
	if len(items) != 0 {
		t.Fatalf("start=%d returned %d items, want 0", pagingFixtureCards, len(items))
	}
	if total != int64(pagingFixtureCards) {
		t.Fatalf("past-end page TotalRecordCount = %d, want %d", total, pagingFixtureCards)
	}
}

// 逐页翻到底：每页都满、所有页拼起来正好是折叠后的全部卡片，无重复无遗漏。
func TestEmbyItemsPagingWalksAllCardsWithoutGapsOrDuplicates(t *testing.T) {
	svc := newTestEmbyService(t)
	libID := seedEmbyPagingFixture(t, svc)

	const pageSize = 100
	firstSeen := make(map[string]int, pagingFixtureCards)
	pages := 0
	for start := 0; ; start += pageSize {
		items, total := embyPagingPage(t, svc, libID, start, pageSize)
		if total != int64(pagingFixtureCards) {
			t.Fatalf("start=%d TotalRecordCount = %d, want %d", start, total, pagingFixtureCards)
		}
		if len(items) == 0 {
			break
		}
		if len(items) != pageSize {
			t.Fatalf("start=%d returned %d items, want %d", start, len(items), pageSize)
		}
		for _, item := range items {
			id, _ := item["Id"].(string)
			if id == "" {
				t.Fatalf("start=%d returned an item without Id", start)
			}
			if prev, ok := firstSeen[id]; ok {
				t.Fatalf("duplicate id %q at start=%d (first seen at start=%d)", id, start, prev)
			}
			firstSeen[id] = start
		}
		t.Logf("page start=%d items=%d total=%d", start, len(items), total)
		pages++
		if pages > pagingFixtureCards/pageSize+2 {
			t.Fatalf("pagination did not terminate after %d pages", pages)
		}
	}
	if len(firstSeen) != pagingFixtureCards {
		t.Fatalf("walked %d cards in %d pages, want %d", len(firstSeen), pages, pagingFixtureCards)
	}
	if pages != pagingFixtureCards/pageSize {
		t.Fatalf("walked %d pages, want %d", pages, pagingFixtureCards/pageSize)
	}
}
