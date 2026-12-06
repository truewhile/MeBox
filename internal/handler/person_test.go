package handler

import (
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"testing"

	"github.com/gin-gonic/gin"
	"github.com/glebarez/sqlite"
	"go.uber.org/zap"
	"gorm.io/gorm"

	"github.com/truewhile/MeBox/internal/config"
	"github.com/truewhile/MeBox/internal/model"
	"github.com/truewhile/MeBox/internal/repository"
	"github.com/truewhile/MeBox/internal/service"
)

// newPersonHandlerContainer 建一套带人员数据的内存库与容器。
//
// 数据固定为「演员乙（cast，角色 主角）+ 导演甲（crew，Director）」，两条
// 关系挂在同一部媒体上，作品表与 Emby People 都靠它断言。
func newPersonHandlerContainer(t *testing.T) (*service.Container, *repository.Container, string) {
	t.Helper()
	gin.SetMode(gin.TestMode)
	db, err := gorm.Open(sqlite.Open(":memory:"), &gorm.Config{})
	if err != nil {
		t.Fatalf("open sqlite: %v", err)
	}
	// :memory: 每个连接一份库，限成单连接避免查询走到空实例上。
	if sqlDB, err := db.DB(); err == nil {
		sqlDB.SetMaxOpenConns(1)
		t.Cleanup(func() { _ = sqlDB.Close() })
	}
	if err := db.AutoMigrate(&model.Person{}, &model.MediaPerson{}, &model.Media{}, &model.Library{}); err != nil {
		t.Fatalf("migrate: %v", err)
	}
	repos := repository.New(db)

	media := &model.Media{
		Base:  model.Base{ID: "media-person-handler"},
		Title: "落库电影",
		Path:  "/media/movies/handler.mkv",
		Year:  2023,
	}
	if err := repos.Media.Upsert(t.Context(), media); err != nil {
		t.Fatalf("upsert media: %v", err)
	}
	persons := []*model.Person{
		{ID: "person-actor", Name: "演员乙", TMDBPersonID: 9102, Source: model.PersonSourceTMDB, Popularity: 9.5, Overview: "一位演员。"},
		{ID: "person-director", Name: "导演甲", TMDBPersonID: 9101, Source: model.PersonSourceTMDB, Popularity: 1.5,
			ProfileURL: "https://image.example/t/p/w300/director.jpg", Birthday: "1970-01-01", PlaceOfBirth: "上海"},
	}
	for _, person := range persons {
		if _, err := repos.Person.UpsertPerson(t.Context(), person); err != nil {
			t.Fatalf("upsert person: %v", err)
		}
	}
	relations := []*model.MediaPerson{
		{MediaID: media.ID, PersonID: "person-actor", Kind: model.MediaPersonKindCast, Role: "主角", Order: 0, TMDBPersonID: 9102},
		{MediaID: media.ID, PersonID: "person-director", Kind: model.MediaPersonKindCrew, Job: "Director", Department: "Directing", TMDBPersonID: 9101},
	}
	for _, rel := range relations {
		if err := repos.Person.UpsertMediaPerson(t.Context(), rel); err != nil {
			t.Fatalf("upsert relation: %v", err)
		}
	}

	query := service.NewPersonQueryService(&config.Config{}, zap.NewNop(), repos)
	svc := &service.Container{
		Repo:        repos,
		PersonQuery: query,
		Emby:        service.NewEmbyService(&config.Config{}, zap.NewNop(), repos).SetPersonQuery(query),
	}
	return svc, repos, media.ID
}

// TestListPersonsHandlerReturnsItemsAndTotal 覆盖 GET /api/persons 的分页契约。
func TestListPersonsHandlerReturnsItemsAndTotal(t *testing.T) {
	svc, _, _ := newPersonHandlerContainer(t)

	w := httptest.NewRecorder()
	c, _ := gin.CreateTestContext(w)
	c.Request = httptest.NewRequest(http.MethodGet, "/api/persons?page=1&limit=24", nil)
	listPersonsHandler(svc)(c)

	if w.Code != http.StatusOK {
		t.Fatalf("status = %d body=%s", w.Code, w.Body.String())
	}
	var payload struct {
		Items []service.PersonView `json:"items"`
		Total int64                `json:"total"`
		Page  int                  `json:"page"`
	}
	if err := json.Unmarshal(w.Body.Bytes(), &payload); err != nil {
		t.Fatalf("decode: %v body=%s", err, w.Body.String())
	}
	if payload.Total != 2 || len(payload.Items) != 2 {
		t.Fatalf("total=%d items=%d, want 2/2: %s", payload.Total, len(payload.Items), w.Body.String())
	}
	// popularity desc：演员乙（9.5）必须排在导演甲（1.5）前面。
	if payload.Items[0].Name != "演员乙" || payload.Items[1].Name != "导演甲" {
		t.Fatalf("排序不对: %#v", payload.Items)
	}
	if payload.Items[1].ProfileURL == "" || payload.Items[1].Birthday != "1970-01-01" {
		t.Fatalf("人员字段没透出: %#v", payload.Items[1])
	}
}

// TestListPersonsHandlerFiltersByQuery 覆盖 ?query= 模糊搜索。
func TestListPersonsHandlerFiltersByQuery(t *testing.T) {
	svc, _, _ := newPersonHandlerContainer(t)

	w := httptest.NewRecorder()
	c, _ := gin.CreateTestContext(w)
	c.Request = httptest.NewRequest(http.MethodGet, "/api/persons?query=%E6%BC%94%E5%91%98", nil)
	listPersonsHandler(svc)(c)

	var payload struct {
		Items []service.PersonView `json:"items"`
		Total int64                `json:"total"`
	}
	if err := json.Unmarshal(w.Body.Bytes(), &payload); err != nil {
		t.Fatalf("decode: %v body=%s", err, w.Body.String())
	}
	if payload.Total != 1 || len(payload.Items) != 1 || payload.Items[0].Name != "演员乙" {
		t.Fatalf("搜索结果 = %#v total=%d", payload.Items, payload.Total)
	}
}

// TestGetPersonHandlerReturnsCredits 覆盖 GET /api/persons/:id 的详情与作品表。
func TestGetPersonHandlerReturnsCredits(t *testing.T) {
	svc, _, mediaID := newPersonHandlerContainer(t)

	w := httptest.NewRecorder()
	c, _ := gin.CreateTestContext(w)
	c.Params = gin.Params{{Key: "id", Value: "person-actor"}}
	c.Request = httptest.NewRequest(http.MethodGet, "/api/persons/person-actor", nil)
	getPersonHandler(svc)(c)

	if w.Code != http.StatusOK {
		t.Fatalf("status = %d body=%s", w.Code, w.Body.String())
	}
	var detail service.PersonDetail
	if err := json.Unmarshal(w.Body.Bytes(), &detail); err != nil {
		t.Fatalf("decode: %v body=%s", err, w.Body.String())
	}
	if detail.ID != "person-actor" || detail.Name != "演员乙" {
		t.Fatalf("detail = %#v", detail)
	}
	if len(detail.Credits) != 1 {
		t.Fatalf("credits = %d, want 1: %s", len(detail.Credits), w.Body.String())
	}
	credit := detail.Credits[0]
	if credit.MediaID != mediaID || credit.Title != "落库电影" || credit.Character != "主角" || credit.Year != 2023 {
		t.Fatalf("credit = %#v", credit)
	}
}

// TestGetPersonHandlerNotFound 确认未知 id 返回 404 而不是空对象。
func TestGetPersonHandlerNotFound(t *testing.T) {
	svc, _, _ := newPersonHandlerContainer(t)

	w := httptest.NewRecorder()
	c, _ := gin.CreateTestContext(w)
	c.Params = gin.Params{{Key: "id", Value: "person-missing"}}
	c.Request = httptest.NewRequest(http.MethodGet, "/api/persons/person-missing", nil)
	getPersonHandler(svc)(c)

	if w.Code != http.StatusNotFound {
		t.Fatalf("status = %d, want 404 body=%s", w.Code, w.Body.String())
	}
}

// TestEmbyPersonsHandlerReturnsQueryResult 覆盖 Emby GET /Persons 的形状。
func TestEmbyPersonsHandlerReturnsQueryResult(t *testing.T) {
	svc, _, _ := newPersonHandlerContainer(t)

	w := httptest.NewRecorder()
	c, _ := gin.CreateTestContext(w)
	c.Request = httptest.NewRequest(http.MethodGet, "/Persons?Limit=10&StartIndex=0", nil)
	embyPersonsHandler(svc)(c)

	if w.Code != http.StatusOK {
		t.Fatalf("status = %d body=%s", w.Code, w.Body.String())
	}
	var payload struct {
		Items            []model.EmbyPersonInfo `json:"Items"`
		TotalRecordCount int64                  `json:"TotalRecordCount"`
	}
	if err := json.Unmarshal(w.Body.Bytes(), &payload); err != nil {
		t.Fatalf("decode: %v body=%s", err, w.Body.String())
	}
	if payload.TotalRecordCount != 2 || len(payload.Items) != 2 {
		t.Fatalf("total=%d items=%d, want 2/2: %s", payload.TotalRecordCount, len(payload.Items), w.Body.String())
	}
	if payload.Items[0].Type != "Person" || payload.Items[0].Id == "" || payload.Items[0].Name == "" {
		t.Fatalf("人员条目形状不对: %#v", payload.Items[0])
	}
}

// TestEmbyPersonByNameHandlerHitAndMiss 覆盖 Emby GET /Persons/:name 的命中与未命中。
func TestEmbyPersonByNameHandlerHitAndMiss(t *testing.T) {
	svc, _, _ := newPersonHandlerContainer(t)

	w := httptest.NewRecorder()
	c, _ := gin.CreateTestContext(w)
	c.Params = gin.Params{{Key: "name", Value: "导演甲"}}
	c.Request = httptest.NewRequest(http.MethodGet, "/Persons/%E5%AF%BC%E6%BC%94%E7%94%B2", nil)
	embyPersonByNameHandler(svc)(c)

	if w.Code != http.StatusOK {
		t.Fatalf("命中时 status = %d body=%s", w.Code, w.Body.String())
	}
	var info model.EmbyPersonInfo
	if err := json.Unmarshal(w.Body.Bytes(), &info); err != nil {
		t.Fatalf("decode: %v body=%s", err, w.Body.String())
	}
	if info.Id != "person-director" || info.Name != "导演甲" || info.Type != "Person" {
		t.Fatalf("info = %#v", info)
	}
	if info.BirthDate != "1970-01-01" || info.PlaceOfBirth != "上海" || info.PrimaryImageTag == "" {
		t.Fatalf("详情字段没透出: %#v", info)
	}

	miss := httptest.NewRecorder()
	missCtx, _ := gin.CreateTestContext(miss)
	missCtx.Params = gin.Params{{Key: "name", Value: "查无此人"}}
	missCtx.Request = httptest.NewRequest(http.MethodGet, "/Persons/unknown", nil)
	embyPersonByNameHandler(svc)(missCtx)

	if miss.Code != http.StatusNotFound {
		t.Fatalf("未命中时 status = %d, want 404 body=%s", miss.Code, miss.Body.String())
	}
}

// TestPersonImageHandlerWithoutProfileReturns404 确认没有头像时返回 404（前端降级）。
func TestPersonImageHandlerWithoutProfileReturns404(t *testing.T) {
	svc, _, _ := newPersonHandlerContainer(t)
	svc.ImageProxy = service.NewImageProxy(&config.Config{}, zap.NewNop())

	w := httptest.NewRecorder()
	c, _ := gin.CreateTestContext(w)
	c.Params = gin.Params{{Key: "id", Value: "person-actor"}}
	c.Request = httptest.NewRequest(http.MethodGet, "/api/persons/person-actor/image", nil)
	personImageHandler(svc)(c)

	if w.Code != http.StatusNotFound {
		t.Fatalf("status = %d, want 404 body=%s", w.Code, w.Body.String())
	}
}
