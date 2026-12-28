package service

import (
	"context"
	"os"
	"path/filepath"
	"strings"
	"unicode/utf8"

	"go.uber.org/zap"

	"github.com/truewhile/MeBox/internal/config"
	"github.com/truewhile/MeBox/internal/model"
	"github.com/truewhile/MeBox/internal/repository"
)

// personOverviewSummaryRunes 是人员简介在列表类响应里的截断长度。
//
// Emby 的 /Persons 列表会被客户端整页拉取，把几 KB 的传记全量下发只是浪费
// 带宽；列表只给一句摘要，完整简介留在 /api/persons/{id}。
const personOverviewSummaryRunes = 160

// PersonView 是人员的基础视图，列表与详情共用。
//
// 字段全部取自 persons 表，不额外查 TMDb：查询接口只负责把已落库的数据读出来，
// 缺什么由采集侧补，避免一次列表请求打出几十次外部 API。
type PersonView struct {
	ID           string  `json:"id"`
	Name         string  `json:"name"`
	OriginalName string  `json:"original_name,omitempty"`
	ProfileURL   string  `json:"profile_url,omitempty"`
	AvatarPath   string  `json:"avatar_path,omitempty"`
	Overview     string  `json:"overview,omitempty"`
	Birthday     string  `json:"birthday,omitempty"`
	Deathday     string  `json:"deathday,omitempty"`
	PlaceOfBirth string  `json:"place_of_birth,omitempty"`
	Gender       int     `json:"gender"`
	Popularity   float64 `json:"popularity"`
	KnownFor     string  `json:"known_for,omitempty"`
	// TMDBPersonID 供本地头像按 id 匹配：名字会撞车（同名不同人）、译名会分错桶，
	// 只有 id 能唯一定位。0 表示这条人员没有 TMDb 来源。
	TMDBPersonID int64 `json:"tmdb_person_id,omitempty"`
}

// PersonCreditView 是人员作品表的一行。
type PersonCreditView struct {
	MediaID   string `json:"media_id"`
	Title     string `json:"title"`
	PosterURL string `json:"poster_url,omitempty"`
	Year      int    `json:"year"`
	Type      string `json:"type,omitempty"`
	Character string `json:"character,omitempty"`
	Job       string `json:"job,omitempty"`
	Kind      string `json:"kind,omitempty"`
}

// PersonDetail 是人员详情：基础视图 + 作品表。
type PersonDetail struct {
	PersonView
	Credits []PersonCreditView `json:"credits"`
}

// MediaPersonView 是「某条媒体的一位演职员」，媒体详情与 Emby People 共用。
//
// Role 走 Emby 的类型语义（Actor / Director / Writer / Producer），Character
// 是角色名（crew 用职务名）：Emby 客户端把 Role 当角色名展示，而本站前端需要
// 一个可分组的人员类型，两个字段各管一件事，不合并。
type MediaPersonView struct {
	ID         string `json:"id"`
	Name       string `json:"name"`
	Kind       string `json:"kind"`
	Role       string `json:"role"`
	Character  string `json:"character,omitempty"`
	Job        string `json:"job,omitempty"`
	Department string `json:"department,omitempty"`
	Order      int    `json:"order"`
	ProfileURL string `json:"profile_url,omitempty"`
	// AvatarPath 是本地头像绝对路径，空串表示还没下载过。前端用它判断「这个人有没有图」。
	AvatarPath string `json:"avatar_path,omitempty"`
}

// PersonQueryService 是人员数据的只读查询服务。
//
// 与 PersonSyncService 分工明确：那个负责从 TMDb 采集写库，这个只查库并组装
// 视图，不发任何外部请求。HTTP 接口与 Emby 兼容层都只依赖这一层。
type PersonQueryService struct {
	cfg  *config.Config
	log  *zap.Logger
	repo *repository.PersonRepository
}

// NewPersonQueryService 构造人员查询服务。repos 为空时所有方法返回空结果，
// 未接数据库的测试与命令行工具都不需要额外判空。
func NewPersonQueryService(cfg *config.Config, log *zap.Logger, repos *repository.Container) *PersonQueryService {
	if log == nil {
		log = zap.NewNop()
	}
	var personRepo *repository.PersonRepository
	if repos != nil {
		personRepo = repos.Person
	}
	return &PersonQueryService{cfg: cfg, log: log, repo: personRepo}
}

// Search 按名称搜索人员，空 query 表示按热门度列出全部。
func (s *PersonQueryService) Search(ctx context.Context, query string, offset, limit int) ([]PersonView, int64, error) {
	if s == nil || s.repo == nil {
		return []PersonView{}, 0, nil
	}
	rows, total, err := s.repo.SearchPersons(ctx, query, offset, limit)
	if err != nil {
		return nil, 0, err
	}
	return personViews(rows), total, nil
}

// Person 按主键取一位人员，未找到返回 (nil, nil)。
func (s *PersonQueryService) Person(ctx context.Context, id string) (*PersonView, error) {
	if s == nil || s.repo == nil {
		return nil, nil
	}
	row, err := s.repo.GetPersonByID(ctx, strings.TrimSpace(id))
	if err != nil || row == nil {
		return nil, err
	}
	view := personView(*row)
	return &view, nil
}

// PersonByName 按名字取一位人员，未找到返回 (nil, nil)。Emby 的
// /Persons/{Name} 走这条路。
func (s *PersonQueryService) PersonByName(ctx context.Context, name string) (*PersonView, error) {
	if s == nil || s.repo == nil {
		return nil, nil
	}
	row, err := s.repo.FindPersonByName(ctx, name)
	if err != nil || row == nil {
		return nil, err
	}
	view := personView(*row)
	return &view, nil
}

// Detail 返回人员详情（基础视图 + 作品表）。未找到返回 (nil, nil)。
func (s *PersonQueryService) Detail(ctx context.Context, id string) (*PersonDetail, error) {
	if s == nil || s.repo == nil {
		return nil, nil
	}
	row, err := s.repo.GetPersonByID(ctx, strings.TrimSpace(id))
	if err != nil || row == nil {
		return nil, err
	}
	credits, err := s.repo.ListPersonCredits(ctx, row.ID, 200)
	if err != nil {
		return nil, err
	}
	out := &PersonDetail{
		PersonView: personView(*row),
		Credits:    make([]PersonCreditView, 0, len(credits)),
	}
	for _, credit := range credits {
		out.Credits = append(out.Credits, personCreditView(credit))
	}
	return out, nil
}

// ProfileURL 返回人员的头像地址，id 与显示名称都接受，查不到返回空串。
//
// 图片接口的路径参数既可能来自本站的 id，也可能是 Emby 客户端塞进来的显示
// 名称，所以两段都试；两次查询都是主键/索引命中，代价可忽略。
func (s *PersonQueryService) ProfileURL(ctx context.Context, idOrName string) string {
	if s == nil || s.repo == nil {
		return ""
	}
	key := strings.TrimSpace(idOrName)
	if key == "" {
		return ""
	}
	if row, err := s.repo.GetPersonByID(ctx, key); err == nil && row != nil {
		return s.personImageSource(row)
	}
	if row, err := s.repo.FindPersonByName(ctx, key); err == nil && row != nil {
		return s.personImageSource(row)
	}
	return ""
}

// personImageSource 决定这位人员的头像从哪来：本地文件优先，远程地址兜底。
//
// 必须 stat 一次：avatar_path 里记的路径可能因为手工清理目录、换盘符而失效，
// 直接返回死路径会让图片代理 404，反而不如回退到远程地址。
// 历史行可能存的是相对路径（DataDir 默认 "./data"），这里 Abs 一次再 stat：
// 图片代理的白名单是按绝对路径比对的，相对路径一定被判越权。
func (s *PersonQueryService) personImageSource(row *model.Person) string {
	if row == nil {
		return ""
	}
	local := strings.TrimSpace(row.AvatarPath)
	if local != "" && !filepath.IsAbs(local) {
		if abs, err := filepath.Abs(local); err == nil {
			local = abs
		}
	}
	if local != "" {
		if info, err := os.Stat(local); err == nil && info.Size() > 0 {
			return local
		}
	}
	return strings.TrimSpace(row.ProfileURL)
}

// PeopleForMedia 返回一条媒体的演职员视图，按关系表的 kind / order 排好序。
//
// 采集侧写入的顺序就是片尾字幕顺序（cast 的 billing_order），这里不再重排：
// Emby 客户端、媒体详情页、后续人员页读同一份顺序，才不会出现三处不一致。
func (s *PersonQueryService) PeopleForMedia(ctx context.Context, mediaID string) ([]MediaPersonView, error) {
	mediaID = strings.TrimSpace(mediaID)
	if s == nil || s.repo == nil || mediaID == "" {
		return []MediaPersonView{}, nil
	}
	relations, err := s.repo.ListMediaPeople(ctx, mediaID)
	if err != nil {
		return nil, err
	}
	if len(relations) == 0 {
		return []MediaPersonView{}, nil
	}
	ids := make([]string, 0, len(relations))
	seen := make(map[string]struct{}, len(relations))
	for _, rel := range relations {
		if _, ok := seen[rel.PersonID]; ok {
			continue
		}
		seen[rel.PersonID] = struct{}{}
		ids = append(ids, rel.PersonID)
	}
	persons, err := s.repo.GetPersonsByIDs(ctx, ids)
	if err != nil {
		return nil, err
	}
	byID := make(map[string]model.Person, len(persons))
	for _, person := range persons {
		byID[person.ID] = person
	}
	views := make([]MediaPersonView, 0, len(relations))
	for _, rel := range relations {
		person, ok := byID[rel.PersonID]
		if !ok {
			// 人员行被删但关系行还在：直接跳过，不要下发只有 id 的空壳。
			continue
		}
		views = append(views, MediaPersonView{
			ID:         person.ID,
			Name:       person.Name,
			Kind:       rel.Kind,
			Role:       mediaPersonRole(rel.Kind, rel.Job),
			Character:  mediaPersonCharacter(rel),
			Job:        strings.TrimSpace(rel.Job),
			Department: strings.TrimSpace(rel.Department),
			Order:      rel.Order,
			ProfileURL: strings.TrimSpace(person.ProfileURL),
			AvatarPath: strings.TrimSpace(person.AvatarPath),
		})
	}
	return views, nil
}

// personView 把 person 行转成视图。
func personView(row model.Person) PersonView {
	return PersonView{
		ID:           row.ID,
		Name:         row.Name,
		OriginalName: row.OriginalName,
		TMDBPersonID: row.TMDBPersonID,
		ProfileURL:   row.ProfileURL,
		AvatarPath:   row.AvatarPath,
		Overview:     row.Overview,
		Birthday:     row.Birthday,
		Deathday:     row.Deathday,
		PlaceOfBirth: row.PlaceOfBirth,
		Gender:       row.Gender,
		Popularity:   row.Popularity,
		KnownFor:     row.KnownFor,
	}
}

// personViews 批量转换，保证空结果返回空切片而不是 nil（JSON 里是 [] 不是 null）。
func personViews(rows []model.Person) []PersonView {
	views := make([]PersonView, 0, len(rows))
	for _, row := range rows {
		views = append(views, personView(row))
	}
	return views
}

// personCreditView 把作品行转成视图，类型为空时按季集推断。
func personCreditView(credit repository.PersonCredit) PersonCreditView {
	mediaType := strings.TrimSpace(credit.Type)
	if mediaType == "" {
		mediaType = "movie"
	}
	return PersonCreditView{
		MediaID:   credit.MediaID,
		Title:     credit.Title,
		PosterURL: credit.PosterURL,
		Year:      credit.Year,
		Type:      mediaType,
		Character: credit.Character,
		Job:       credit.Job,
		Kind:      credit.Kind,
	}
}

// mediaPersonRole 把关系行映射成 Emby 的人员类型。
//
// 采集侧只把导演 / 编剧 / 剧本 / 制片写进 media_people，所以 crew 里出现
// 其他职务只可能是历史数据；统一按 Producer 输出，至少不会把制片人误标成演员。
func mediaPersonRole(kind, job string) string {
	if strings.EqualFold(strings.TrimSpace(kind), model.MediaPersonKindCast) {
		return "Actor"
	}
	switch strings.ToLower(strings.TrimSpace(job)) {
	case "director":
		return "Director"
	case "writer", "screenplay", "story":
		return "Writer"
	default:
		return "Producer"
	}
}

// mediaPersonCharacter 取展示用的「角色名」：cast 用角色名，crew 用职务名。
func mediaPersonCharacter(rel model.MediaPerson) string {
	if role := strings.TrimSpace(rel.Role); role != "" {
		return role
	}
	if job := strings.TrimSpace(rel.Job); job != "" {
		return job
	}
	return strings.TrimSpace(rel.Department)
}

// summarizePersonOverview 截断简介到列表用的摘要长度，按 rune 截断避免切坏中文。
func summarizePersonOverview(overview string) string {
	overview = strings.TrimSpace(overview)
	if overview == "" || utf8.RuneCountInString(overview) <= personOverviewSummaryRunes {
		return overview
	}
	runes := []rune(overview)
	return strings.TrimSpace(string(runes[:personOverviewSummaryRunes])) + "…"
}
