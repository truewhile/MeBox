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
