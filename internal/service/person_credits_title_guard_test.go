package service

// 本文件锁住「credits 写入前的文件名可信校验」。
//
// 立规背景（实测 200 条真实数据：正常库 100 / 成人库 100）：
//   - 用 media.title 做 query 无效——它和 year 已被上一次错匹配改写，拿它判定
//     等于自证；成人库只拦得住 36%。
//   - 用 CleanQuery(media.path 的文件名) 做 query 有效：正常库 100/100 通过、
//     成人库 100 条拦 78（排掉三级正片后 97.5%）。
//   - 年份判据零增量（164 条 trusted 的 year_delta 全为 0，年份也被一起改写），
//     所以这里不引入任何年份比较。
//
// 因此判定只看两样：文件名 → CleanQuery → 与本次 TMDb 详情的 title /
// original_title 比对。media.title 从头到尾不参与。

import (
	"context"
	"net/http"
	"sync/atomic"
	"testing"

	"gorm.io/gorm"

	"github.com/truewhile/MeBox/internal/model"
)

const (
	// guardMovieTMDbID / guardMovieTitle / guardMoviePath 是正常片样本：
	// 文件名清洗后正好是 TMDb 标题「某电影」。
	guardMovieTMDbID = 731
	guardMovieTitle  = "某电影"
	guardMoviePath   = "/media/library/某电影 (2025)/某电影 (2025) - 2160p.mkv"

	// guardAdultPath 是成人库的真实形态：文件名是番号（占位），TMDb 蹭到的条目
	// 标题却是一个字母。
	guardAdultPath = "/media/library/某番号.strm"
)

// newCreditsGuardService 起一个假 TMDb：/movie/731 返回给定标题 + 1 个演员。
// hits 记录详情端点被请求了几次（空文件名场景要断言「一次都没发」）。
func newCreditsGuardService(t *testing.T, detailTitle string, hits *atomic.Int64) (*PersonSyncService, *gorm.DB) {
	t.Helper()
	mux := http.NewServeMux()
	mux.HandleFunc("/movie/731", func(w http.ResponseWriter, r *http.Request) {
		if hits != nil {
			hits.Add(1)
		}
		writeJSON(w, map[string]any{
			"title": detailTitle,
			"credits": map[string]any{
				"cast": []map[string]any{
					{"id": 901, "name": "演员甲", "character": "主角", "order": 0},
				},
				"crew": []map[string]any{},
			},
		})
	})
	return newPersonSyncTestService(t, mux)
}

// TestCreditsFilenameGuardWritesWhenFilenameMatches 覆盖正常片：文件名与 TMDb
// 标题一致时照旧写演职员。
func TestCreditsFilenameGuardWritesWhenFilenameMatches(t *testing.T) {
	svc, db := newCreditsGuardService(t, guardMovieTitle, nil)

	res, err := svc.SyncCredits(context.Background(), PersonCreditsTarget{
		MediaID:   "m-731",
		MediaPath: guardMoviePath,
		TMDbID:    guardMovieTMDbID,
		MediaType: "movie",
	})
	if err != nil {
		t.Fatalf("sync credits: %v", err)
	}
	if res.Cast != 1 || res.Persons != 1 {
		t.Fatalf("result = %#v, want 1 cast / 1 person", res)
	}
	if got := countRows(t, db, &model.MediaPerson{}); got != 1 {
		t.Fatalf("media_people = %d, want 1", got)
	}
	if got := countRows(t, db, &model.Person{}); got != 1 {
		t.Fatalf("persons = %d, want 1", got)
	}
}

// TestCreditsFilenameGuardSkipsAdultCode 覆盖成人库真实场景：文件名是番号，
// TMDb 蹭到的条目标题是「A」——必须跳过，且 persistCredits 一次都不许跑。
func TestCreditsFilenameGuardSkipsAdultCode(t *testing.T) {
	svc, db := newCreditsGuardService(t, "A", nil)

	res, err := svc.SyncCredits(context.Background(), PersonCreditsTarget{
		MediaID:   "m-adult",
		MediaPath: guardAdultPath,
		TMDbID:    guardMovieTMDbID,
		MediaType: "movie",
	})
	if err != nil {
		t.Fatalf("skip must not error: %v", err)
	}
	if res.Cast != 0 || res.Crew != 0 || res.Persons != 0 {
		t.Fatalf("result = %#v, want zero", res)
	}
	// persistCredits 没被调用 = 一行都没写。
	if got := countRows(t, db, &model.MediaPerson{}); got != 0 {
		t.Fatalf("media_people = %d, want 0（不可信的匹配不许写）", got)
	}
	if got := countRows(t, db, &model.Person{}); got != 0 {
		t.Fatalf("persons = %d, want 0", got)
	}
}

// TestCreditsFilenameGuardSkipsEmptyPath 覆盖拿不到文件名的情况：直接跳过，
// 连 TMDb 详情都不该请求（没有判定依据就不花配额、不写库）。
func TestCreditsFilenameGuardSkipsEmptyPath(t *testing.T) {
	var hits atomic.Int64
	svc, db := newCreditsGuardService(t, guardMovieTitle, &hits)

	res, err := svc.SyncCredits(context.Background(), PersonCreditsTarget{
		MediaID:   "m-nopath",
		TMDbID:    guardMovieTMDbID,
		MediaType: "movie",
	})
	if err != nil {
		t.Fatalf("skip must not error: %v", err)
	}
	if res.Cast != 0 || res.Crew != 0 {
		t.Fatalf("result = %#v, want zero", res)
	}
	if got := hits.Load(); got != 0 {
		t.Fatalf("tmdb detail hits = %d, want 0（没有文件名不该发请求）", got)
	}
	if got := countRows(t, db, &model.MediaPerson{}); got != 0 {
		t.Fatalf("media_people = %d, want 0", got)
	}
}

// TestCreditsFilenameGuardIgnoresPollutedMediaTitle 覆盖「title 被污染但文件名
// 正确」：库里 media.title 已被上次错匹配改成「A」，文件名仍是「某电影 (2025)」…
// 判定只看文件名，所以照样写入。
func TestCreditsFilenameGuardIgnoresPollutedMediaTitle(t *testing.T) {
	svc, db := newCreditsGuardService(t, guardMovieTitle, nil)

	media := &model.Media{LibraryID: "lib-1", Title: "A", Path: guardMoviePath}
	if err := db.Create(media).Error; err != nil {
		t.Fatalf("seed media: %v", err)
	}

	res, err := svc.SyncCredits(context.Background(), PersonCreditsTarget{
		MediaID:   media.ID,
		MediaPath: media.Path,
		TMDbID:    guardMovieTMDbID,
		MediaType: "movie",
	})
	if err != nil {
		t.Fatalf("sync credits: %v", err)
	}
	if res.Cast != 1 {
		t.Fatalf("result = %#v, want 1 cast（判定不看 media.title）", res)
	}
	if got := countRows(t, db, &model.MediaPerson{}); got != 1 {
		t.Fatalf("media_people = %d, want 1", got)
	}
}

// TestCreditsFilenameGuardPrefersFilenameOverMediaTitle 覆盖反例：库里
// media.title 是「某电影」（看着对），但文件名是番号（占位）→ 跳过。
// 只有这一条能证明判定以文件名为准、不是拿 media.title 自证。
func TestCreditsFilenameGuardPrefersFilenameOverMediaTitle(t *testing.T) {
	svc, db := newCreditsGuardService(t, guardMovieTitle, nil)

	media := &model.Media{LibraryID: "lib-1", Title: guardMovieTitle, Path: guardAdultPath}
	if err := db.Create(media).Error; err != nil {
		t.Fatalf("seed media: %v", err)
	}

	res, err := svc.SyncCredits(context.Background(), PersonCreditsTarget{
		MediaID:   media.ID,
		MediaPath: media.Path,
		TMDbID:    guardMovieTMDbID,
		MediaType: "movie",
	})
	if err != nil {
		t.Fatalf("skip must not error: %v", err)
	}
	if res.Cast != 0 || res.Persons != 0 {
		t.Fatalf("result = %#v, want zero（media.title 对不算数，文件名才算）", res)
	}
	if got := countRows(t, db, &model.MediaPerson{}); got != 0 {
		t.Fatalf("media_people = %d, want 0", got)
	}
}

// TestCreditsFilenameGuardSkipDoesNotPrune 覆盖「跳过 ≠ 清空」：先按正确文件名
// 写一次，再拿对不上的文件名跑一次，旧关系必须原样留着（skip 不 prune、不重写）。
func TestCreditsFilenameGuardSkipDoesNotPrune(t *testing.T) {
	svc, db := newCreditsGuardService(t, guardMovieTitle, nil)
	ctx := context.Background()

	if _, err := svc.SyncCredits(ctx, PersonCreditsTarget{
		MediaID:   "m-731",
		MediaPath: guardMoviePath,
		TMDbID:    guardMovieTMDbID,
		MediaType: "movie",
	}); err != nil {
		t.Fatalf("sync #1: %v", err)
	}
	if got := countRows(t, db, &model.MediaPerson{}); got != 1 {
		t.Fatalf("media_people after sync #1 = %d, want 1", got)
	}

	// 第二次文件名对不上：不许写、不许 prune。
	if _, err := svc.SyncCredits(ctx, PersonCreditsTarget{
		MediaID:   "m-731",
		MediaPath: guardAdultPath,
		TMDbID:    guardMovieTMDbID,
		MediaType: "movie",
	}); err != nil {
		t.Fatalf("sync #2: %v", err)
	}
	if got := countRows(t, db, &model.MediaPerson{}); got != 1 {
		t.Fatalf("media_people after skip = %d, want 1（跳过不能清掉旧关系）", got)
	}
	if got := countRows(t, db, &model.Person{}); got != 1 {
		t.Fatalf("persons after skip = %d, want 1", got)
	}
}
