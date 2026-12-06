package service

import (
	"context"
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"strings"
	"sync/atomic"
	"testing"

	"go.uber.org/zap"
	"gorm.io/gorm"

	"github.com/truewhile/MeBox/internal/config"
	"github.com/truewhile/MeBox/internal/model"
	"github.com/truewhile/MeBox/internal/repository"
)

// newPersonSyncTestService 起一个假 TMDb + 内存库，返回可用的采集服务。
// limiter 间隔置 0：单测不该为限流等 250ms × N。
func newPersonSyncTestService(t *testing.T, handler http.Handler) (*PersonSyncService, *gorm.DB) {
	t.Helper()
	server := httptest.NewServer(handler)
	t.Cleanup(server.Close)
	cfg := &config.Config{Secrets: config.SecretsConfig{
		TMDbAPIKey:     "test-key",
		TMDbAPIProxy:   server.URL,
		TMDbImageProxy: "https://image.example/t/p",
	}}
	db := newServiceTestDB(t)
	svc := NewPersonSyncService(cfg, zap.NewNop(), repository.New(db)).
		SetTMDbProvider(NewTMDbProvider(cfg, zap.NewNop(), nil))
	svc.limiter = newTMDbRateLimiter(0)
	return svc, db
}

func writeJSON(w http.ResponseWriter, v any) {
	w.Header().Set("Content-Type", "application/json")
	_ = json.NewEncoder(w).Encode(v)
}

func countRows(t *testing.T, db *gorm.DB, m any) int64 {
	t.Helper()
	var n int64
	if err := db.Model(m).Count(&n).Error; err != nil {
		t.Fatalf("count %T: %v", m, err)
	}
	return n
}

// requireAppendToResponse 断言详情请求带上了人员采集需要的三个 append 项。
func requireAppendToResponse(t *testing.T, r *http.Request) {
	t.Helper()
	appendTo := r.URL.Query().Get("append_to_response")
	for _, want := range []string{"genres", "credits", "aggregate_credits"} {
		if !strings.Contains(appendTo, want) {
			t.Fatalf("append_to_response = %q, missing %q", appendTo, want)
		}
	}
}

func TestPersonSyncCreditsPersistsPeopleAndRelations(t *testing.T) {
	mux := http.NewServeMux()
	mux.HandleFunc("/movie/11", func(w http.ResponseWriter, r *http.Request) {
		requireAppendToResponse(t, r)
		writeJSON(w, map[string]any{
			"genres": []map[string]any{{"name": "剧情"}},
			"credits": map[string]any{
				"cast": []map[string]any{
					{"id": 101, "name": "演员甲", "character": "主角", "profile_path": "/a.jpg", "order": 0,
						"popularity": 5.5, "known_for_department": "Acting", "gender": 2},
					{"id": 102, "name": "演员乙", "character": "配角", "profile_path": "", "order": 3, "gender": 1},
				},
				"crew": []map[string]any{
					{"id": 201, "name": "导演甲", "job": "Director", "department": "Directing", "profile_path": "/d.jpg", "gender": 2},
					{"id": 202, "name": "编剧甲", "job": "Writer", "department": "Writing"},
					{"id": 203, "name": "制片甲", "job": "Producer", "department": "Production"},
					{"id": 204, "name": "录音师", "job": "Sound", "department": "Sound"}, // 非主创，应被过滤
					{"id": 101, "name": "演员甲", "job": "Director", "department": "Directing"},
				},
			},
		})
	})
	svc, db := newPersonSyncTestService(t, mux)

	res, err := svc.SyncMediaCredits(context.Background(), "m-1", 11, "movie")
	if err != nil {
		t.Fatalf("sync credits: %v", err)
	}
	if res.Cast != 2 || res.Crew != 4 {
		t.Fatalf("result cast=%d crew=%d, want 2/4", res.Cast, res.Crew)
	}
	if got := countRows(t, db, &model.Person{}); got != 5 {
		t.Fatalf("persons = %d, want 5", got)
	}
	if got := countRows(t, db, &model.MediaPerson{}); got != 6 {
		t.Fatalf("media_people = %d, want 6", got)
	}

	var actor model.Person
	if err := db.Where("tmdb_person_id = ?", 101).First(&actor).Error; err != nil {
		t.Fatalf("load person 101: %v", err)
	}
	if actor.Name != "演员甲" || actor.Source != model.PersonSourceTMDB {
		t.Fatalf("unexpected person: %#v", actor)
	}
	if actor.ProfileURL != "https://image.example/t/p/w300/a.jpg" {
		t.Fatalf("profile_url = %q", actor.ProfileURL)
	}
	if actor.KnownFor != "Acting" || actor.Popularity != 5.5 || actor.Gender != 2 {
		t.Fatalf("credit fields not stored: %#v", actor)
	}

	var castRel model.MediaPerson
	if err := db.Where("media_id = ? AND person_id = ? AND kind = ?", "m-1", actor.ID, model.MediaPersonKindCast).
		First(&castRel).Error; err != nil {
		t.Fatalf("load cast relation: %v", err)
	}
	if castRel.Role != "主角" || castRel.Order != 0 || castRel.TMDBPersonID != 101 {
		t.Fatalf("unexpected cast relation: %#v", castRel)
	}

	var directorRel model.MediaPerson
	if err := db.Where("media_id = ? AND person_id = ? AND kind = ? AND job = ?", "m-1", actor.ID, model.MediaPersonKindCrew, "Director").
		First(&directorRel).Error; err != nil {
		t.Fatalf("same person should also have a crew relation: %v", err)
	}
	if directorRel.Department != "Directing" {
		t.Fatalf("unexpected crew relation: %#v", directorRel)
	}

	var sound int64
	if err := db.Model(&model.MediaPerson{}).Where("media_id = ? AND tmdb_person_id = ?", "m-1", 204).
		Count(&sound).Error; err != nil {
		t.Fatal(err)
	}
	if sound != 0 {
		t.Fatalf("Sound crew must be filtered out, got %d rows", sound)
	}
}

func TestPersonSyncCreditsIsIdempotentAndRefreshesRole(t *testing.T) {
	var character atomic.Value
	character.Store("主角")
	mux := http.NewServeMux()
	mux.HandleFunc("/movie/11", func(w http.ResponseWriter, r *http.Request) {
		writeJSON(w, map[string]any{
			"credits": map[string]any{
				"cast": []map[string]any{
					{"id": 101, "name": "演员甲", "character": character.Load().(string), "order": 0},
				},
				"crew": []map[string]any{
					{"id": 201, "name": "导演甲", "job": "Director", "department": "Directing"},
				},
			},
		})
	})
	svc, db := newPersonSyncTestService(t, mux)

	for i := 0; i < 3; i++ {
		if _, err := svc.SyncMediaCredits(context.Background(), "m-1", 11, "movie"); err != nil {
			t.Fatalf("sync #%d: %v", i+1, err)
		}
	}
	if got := countRows(t, db, &model.Person{}); got != 2 {
		t.Fatalf("persons after 3 syncs = %d, want 2", got)
	}
	if got := countRows(t, db, &model.MediaPerson{}); got != 2 {
		t.Fatalf("media_people after 3 syncs = %d, want 2", got)
	}

	// TMDb 修了角色名，重抓应就地更新而不是新增一行。
	character.Store("改后的主角")
	if _, err := svc.SyncMediaCredits(context.Background(), "m-1", 11, "movie"); err != nil {
		t.Fatal(err)
	}
	if got := countRows(t, db, &model.MediaPerson{}); got != 2 {
		t.Fatalf("media_people after role refresh = %d, want 2", got)
	}
	var rel model.MediaPerson
	if err := db.Where("media_id = ? AND kind = ?", "m-1", model.MediaPersonKindCast).First(&rel).Error; err != nil {
		t.Fatal(err)
	}
	if rel.Role != "改后的主角" {
		t.Fatalf("role = %q, want 改后的主角", rel.Role)
	}
}

func TestPersonSyncPrunesStaleRelations(t *testing.T) {
	var crewIDs atomic.Value
	crewIDs.Store([]int{201, 202})
	mux := http.NewServeMux()
	mux.HandleFunc("/movie/11", func(w http.ResponseWriter, r *http.Request) {
		crew := make([]map[string]any, 0, 2)
		for _, id := range crewIDs.Load().([]int) {
			crew = append(crew, map[string]any{"id": id, "name": "主创", "job": "Producer", "department": "Production"})
		}
		writeJSON(w, map[string]any{"credits": map[string]any{"cast": []map[string]any{}, "crew": crew}})
	})
	svc, db := newPersonSyncTestService(t, mux)

	if _, err := svc.SyncMediaCredits(context.Background(), "m-1", 11, "movie"); err != nil {
		t.Fatal(err)
	}
	if got := countRows(t, db, &model.MediaPerson{}); got != 2 {
		t.Fatalf("media_people = %d, want 2", got)
	}
	crewIDs.Store([]int{201})
	if _, err := svc.SyncMediaCredits(context.Background(), "m-1", 11, "movie"); err != nil {
		t.Fatal(err)
	}
	if got := countRows(t, db, &model.MediaPerson{}); got != 1 {
		t.Fatalf("media_people after prune = %d, want 1", got)
	}
}

func TestPersonSyncEnrichDetailsKeepsExistingValues(t *testing.T) {
	var biography atomic.Value
	biography.Store("简介A")
	mux := http.NewServeMux()
	mux.HandleFunc("/movie/11", func(w http.ResponseWriter, r *http.Request) {
		writeJSON(w, map[string]any{
			"credits": map[string]any{
				"cast": []map[string]any{{"id": 101, "name": "演员甲", "character": "主角", "profile_path": "/a.jpg"}},
				"crew": []map[string]any{},
			},
		})
	})
	mux.HandleFunc("/person/101", func(w http.ResponseWriter, r *http.Request) {
		writeJSON(w, map[string]any{
			"id": 101, "name": "演员甲",
			"biography":      biography.Load().(string),
			"birthday":       "1970-01-01",
			"deathday":       "",
			"place_of_birth": "北京",
			"profile_path":   "/a.jpg",
			"gender":         2,
			"popularity":     9.5,
		})
	})
	svc, db := newPersonSyncTestService(t, mux)

	if _, err := svc.SyncMediaCredits(context.Background(), "m-1", 11, "movie"); err != nil {
		t.Fatal(err)
	}
	person, err := svc.EnrichPerson(context.Background(), 101)
	if err != nil {
		t.Fatalf("enrich: %v", err)
	}
	if person == nil || person.Overview != "简介A" || person.Birthday != "1970-01-01" || person.PlaceOfBirth != "北京" {
		t.Fatalf("details not filled: %#v", person)
	}
	if person.ProfileURL != "https://image.example/t/p/w300/a.jpg" {
		t.Fatalf("profile_url = %q", person.ProfileURL)
	}

	// 非空字段不允许被补全覆盖（TMDb 的 zh-CN biography 常为空）。
	biography.Store("简介B")
	person, err = svc.EnrichPerson(context.Background(), 101)
	if err != nil {
		t.Fatal(err)
	}
	if person.Overview != "简介A" {
		t.Fatalf("enrich overwrote overview: %q", person.Overview)
	}
	if person.Birthday != "1970-01-01" {
		t.Fatalf("enrich cleared birthday: %q", person.Birthday)
	}
	if got := countRows(t, db, &model.Person{}); got != 1 {
		t.Fatalf("persons = %d, want 1 (enrich must not insert duplicates)", got)
	}
}

func TestPersonSyncTVUsesAggregateCredits(t *testing.T) {
	mux := http.NewServeMux()
	mux.HandleFunc("/tv/22", func(w http.ResponseWriter, r *http.Request) {
		requireAppendToResponse(t, r)
		writeJSON(w, map[string]any{
			"credits": map[string]any{
				"cast": []map[string]any{{"id": 501, "name": "单季演员", "character": "单季角色"}},
				"crew": []map[string]any{},
			},
			"aggregate_credits": map[string]any{
				"cast": []map[string]any{
					{"id": 301, "name": "剧集演员", "order": 1, "gender": 1, "popularity": 3.2,
						"known_for_department": "Acting",
						"roles":                []map[string]any{{"character": "角色A"}}},
				},
				"crew": []map[string]any{
					{"id": 401, "name": "剧集导演", "department": "Directing",
						"jobs": []map[string]any{{"job": "Director"}}},
				},
			},
		})
	})
	svc, db := newPersonSyncTestService(t, mux)

	res, err := svc.SyncMediaCredits(context.Background(), "m-2", 22, "tv")
	if err != nil {
		t.Fatalf("sync tv credits: %v", err)
	}
	if res.Cast != 1 || res.Crew != 1 {
		t.Fatalf("result cast=%d crew=%d, want 1/1", res.Cast, res.Crew)
	}
	if got := countRows(t, db, &model.Person{}); got != 2 {
		t.Fatalf("persons = %d, want 2 (aggregate_credits wins over credits)", got)
	}
	var cast model.MediaPerson
	if err := db.Where("media_id = ? AND kind = ?", "m-2", model.MediaPersonKindCast).First(&cast).Error; err != nil {
		t.Fatal(err)
	}
	if cast.Role != "角色A" || cast.TMDBPersonID != 301 || cast.Order != 1 {
		t.Fatalf("unexpected aggregate cast relation: %#v", cast)
	}
	var crew model.MediaPerson
	if err := db.Where("media_id = ? AND kind = ? AND job = ?", "m-2", model.MediaPersonKindCrew, "Director").First(&crew).Error; err != nil {
		t.Fatal(err)
	}
	if crew.TMDBPersonID != 401 || crew.Department != "Directing" {
		t.Fatalf("unexpected aggregate crew relation: %#v", crew)
	}
}

func TestPersonSyncEmptyCreditsDoesNotFail(t *testing.T) {
	mux := http.NewServeMux()
	mux.HandleFunc("/tv/22", func(w http.ResponseWriter, r *http.Request) {
		writeJSON(w, map[string]any{
			"credits":           map[string]any{"cast": []map[string]any{}, "crew": []map[string]any{}},
			"aggregate_credits": map[string]any{"cast": []map[string]any{}, "crew": []map[string]any{}},
		})
	})
	svc, db := newPersonSyncTestService(t, mux)

	res, err := svc.SyncMediaCredits(context.Background(), "m-2", 22, "tv")
	if err != nil {
		t.Fatalf("empty credits must not error: %v", err)
	}
	if res.Cast != 0 || res.Crew != 0 {
		t.Fatalf("result = %#v, want zero", res)
	}
	if got := countRows(t, db, &model.Person{}); got != 0 {
		t.Fatalf("persons = %d, want 0", got)
	}
	if got := countRows(t, db, &model.MediaPerson{}); got != 0 {
		t.Fatalf("media_people = %d, want 0", got)
	}
}

// TestPersonSyncAdoptsLocalPersonByName 覆盖「同名收养」：Emby / NFO 先灌进来一行
// 没有 tmdb id 的中文人员，同步 TMDb credits 时应当把这行认领成该 tmdb id，
// 行数不增加，中文简介与既有字段保留。
func TestPersonSyncAdoptsLocalPersonByName(t *testing.T) {
	mux := http.NewServeMux()
	mux.HandleFunc("/movie/11", func(w http.ResponseWriter, r *http.Request) {
		writeJSON(w, map[string]any{
			"credits": map[string]any{
				"cast": []map[string]any{
					{"id": 101, "name": "姜武", "character": "Wang Yongzhang", "profile_path": "/jw.jpg",
						"order": 0, "popularity": 7.5, "known_for_department": "Acting", "gender": 2},
				},
				"crew": []map[string]any{},
			},
		})
	})
	svc, db := newPersonSyncTestService(t, mux)

	// Emby / NFO 灌进来的中文行：没有 tmdb id，只有中文简介。
	local := &model.Person{
		ID:       "local-jw",
		Name:     "姜武",
		Source:   model.PersonSourceLocal,
		Overview: "中文简介：姜武，中国演员。",
	}
	if err := db.Create(local).Error; err != nil {
		t.Fatalf("seed local person: %v", err)
	}

	if _, err := svc.SyncMediaCredits(context.Background(), "m-1", 11, "movie"); err != nil {
		t.Fatalf("sync credits: %v", err)
	}
	// 重抓一次仍然一行：收养本身必须幂等。
	if _, err := svc.SyncMediaCredits(context.Background(), "m-1", 11, "movie"); err != nil {
		t.Fatalf("sync credits #2: %v", err)
	}

	if got := countRows(t, db, &model.Person{}); got != 1 {
		t.Fatalf("persons = %d, want 1 (本地行应被收养而不是新增)", got)
	}
	var adopted model.Person
	if err := db.Where("id = ?", "local-jw").First(&adopted).Error; err != nil {
		t.Fatalf("load adopted person: %v", err)
	}
	if adopted.TMDBPersonID != 101 {
		t.Fatalf("tmdb_person_id = %d, want 101", adopted.TMDBPersonID)
	}
	if adopted.Source != model.PersonSourceTMDB {
		t.Fatalf("source = %q, want %q", adopted.Source, model.PersonSourceTMDB)
	}
	if adopted.Name != "姜武" {
		t.Fatalf("name = %q, want 姜武", adopted.Name)
	}
	if adopted.Overview != "中文简介：姜武，中国演员。" {
		t.Fatalf("overview 被覆盖: %q", adopted.Overview)
	}
	if adopted.ProfileURL != "https://image.example/t/p/w300/jw.jpg" {
		t.Fatalf("profile_url = %q, want TMDb 头像补齐", adopted.ProfileURL)
	}

	var rel model.MediaPerson
	if err := db.Where("media_id = ? AND kind = ?", "m-1", model.MediaPersonKindCast).First(&rel).Error; err != nil {
		t.Fatalf("load cast relation: %v", err)
	}
	if rel.PersonID != "local-jw" || rel.TMDBPersonID != 101 {
		t.Fatalf("关系行没有指向被收养的行: %#v", rel)
	}
}

// TestPersonSyncSameNameDifferentTMDBIDInsertsNew 覆盖「同名但不是同一人」：
// 精确同名的那行已经有别的 tmdb id 时不能合并，必须按新行插入。
func TestPersonSyncSameNameDifferentTMDBIDInsertsNew(t *testing.T) {
	mux := http.NewServeMux()
	mux.HandleFunc("/movie/11", func(w http.ResponseWriter, r *http.Request) {
		writeJSON(w, map[string]any{
			"credits": map[string]any{
				"cast": []map[string]any{{"id": 101, "name": "张伟", "character": "主角", "order": 0}},
				"crew": []map[string]any{},
			},
		})
	})
	svc, db := newPersonSyncTestService(t, mux)

	// 库里已有一个同名但属于另一个 TMDb id 的人。
	other := &model.Person{ID: "local-zw", Name: "张伟", Source: model.PersonSourceTMDB, TMDBPersonID: 555}
	if err := db.Create(other).Error; err != nil {
		t.Fatalf("seed other person: %v", err)
	}

	if _, err := svc.SyncMediaCredits(context.Background(), "m-1", 11, "movie"); err != nil {
		t.Fatalf("sync credits: %v", err)
	}

	if got := countRows(t, db, &model.Person{}); got != 2 {
		t.Fatalf("persons = %d, want 2 (同名不同 tmdb id 不合并)", got)
	}
	var kept model.Person
	if err := db.Where("id = ?", "local-zw").First(&kept).Error; err != nil {
		t.Fatalf("load kept person: %v", err)
	}
	if kept.TMDBPersonID != 555 {
		t.Fatalf("已有行被改写: tmdb_person_id = %d, want 555", kept.TMDBPersonID)
	}
	var added model.Person
	if err := db.Where("tmdb_person_id = ?", 101).First(&added).Error; err != nil {
		t.Fatalf("load new person: %v", err)
	}
	if added.ID == "local-zw" {
		t.Fatalf("应该插入新行，实际复用了旧行 %s", added.ID)
	}
}

// TestPersonSyncRoleKeepsCJK 覆盖角色名中文优先：TMDb 只给英文 character，
// 重抓不能把 Emby / NFO 写进来的中文角色名换掉；中文新值仍可刷新。
func TestPersonSyncRoleKeepsCJK(t *testing.T) {
	var character atomic.Value
	character.Store("王永章")
	mux := http.NewServeMux()
	mux.HandleFunc("/movie/11", func(w http.ResponseWriter, r *http.Request) {
		writeJSON(w, map[string]any{
			"credits": map[string]any{
				"cast": []map[string]any{
					{"id": 101, "name": "姜武", "character": character.Load().(string), "order": 0},
				},
				"crew": []map[string]any{},
			},
		})
	})
	svc, db := newPersonSyncTestService(t, mux)

	if _, err := svc.SyncMediaCredits(context.Background(), "m-1", 11, "movie"); err != nil {
		t.Fatalf("sync credits: %v", err)
	}
	loadRole := func() string {
		t.Helper()
		var rel model.MediaPerson
		if err := db.Where("media_id = ? AND kind = ?", "m-1", model.MediaPersonKindCast).First(&rel).Error; err != nil {
			t.Fatalf("load cast relation: %v", err)
		}
		return rel.Role
	}
	if got := loadRole(); got != "王永章" {
		t.Fatalf("role = %q, want 王永章", got)
	}

	// TMDb 重抓给英文角色名：中文不能被覆盖。
	character.Store("Wang Yongzhang")
	if _, err := svc.SyncMediaCredits(context.Background(), "m-1", 11, "movie"); err != nil {
		t.Fatalf("sync credits #2: %v", err)
	}
	if got := loadRole(); got != "王永章" {
		t.Fatalf("role 被英文覆盖: %q", got)
	}
	if got := countRows(t, db, &model.MediaPerson{}); got != 1 {
		t.Fatalf("media_people = %d, want 1", got)
	}

	// 换成中文新值仍然要刷新，否则 TMDb 修了角色名也同步不进来。
	character.Store("王永章（少年）")
	if _, err := svc.SyncMediaCredits(context.Background(), "m-1", 11, "movie"); err != nil {
		t.Fatalf("sync credits #3: %v", err)
	}
	if got := loadRole(); got != "王永章（少年）" {
		t.Fatalf("中文新值没有刷新: %q", got)
	}
}
