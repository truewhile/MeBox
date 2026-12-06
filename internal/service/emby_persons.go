package service

import (
	"context"
	"crypto/sha1"
	"encoding/hex"
	"strings"

	"go.uber.org/zap"

	"github.com/truewhile/MeBox/internal/model"
)

// SetPersonQuery 注入人员查询服务（persons / media_people 的只读视图）。
//
// 未注入时 Emby 兼容层的 People 仍走原有的 TMDb / NFO 实时解析，行为不变；
// 注入后优先读数据库，把采集落库的结构化演职员暴露给客户端。
func (e *EmbyService) SetPersonQuery(query *PersonQueryService) *EmbyService {
	if e != nil {
		e.personQuery = query
	}
	return e
}

// embyPersonImageTag 由头像地址生成稳定短标签（sha1 前 8 位）。
//
// Emby 客户端用 PrimaryImageTag 判断本地缓存是否过期：标签必须随头像变化、
// 与图片 URL 一一对应，所以取内容地址的哈希而不是随机值或行 id —— 换了头像
// 标签才变，同一张头像重启服务后标签也不变。
func embyPersonImageTag(profileURL string) string {
	profileURL = strings.TrimSpace(profileURL)
	if profileURL == "" {
		return ""
	}
	sum := sha1.Sum([]byte(profileURL))
	return hex.EncodeToString(sum[:])[:8]
}

// embyPeopleFromMediaViews 把媒体演职员视图转成 Emby 的 People 数组。
//
// 转成 model.EmbyPerson 而不是直接下发视图：Emby 的字段名是 PascalCase，
// 且不需要 kind / job / department 这些本站内部字段。
func embyPeopleFromMediaViews(views []MediaPersonView) []model.EmbyPerson {
	people := make([]model.EmbyPerson, 0, len(views))
	for _, view := range views {
		if strings.TrimSpace(view.ID) == "" {
			continue
		}
		person := model.EmbyPerson{
			Id:   view.ID,
			Name: view.Name,
			Role: view.Character,
			Type: view.Role,
			// 空头像必须省略 tag，否则客户端会去请求一个永远 404 的图片。
			PrimaryImageTag: embyPersonImageTag(view.ProfileURL),
		}
		people = append(people, person)
	}
	return people
}

// storeMediaPeople 从本地 persons / media_people 表取一条媒体的演职员。
//
// 查询失败（表未迁移、库被锁）按「没有落库数据」处理并退回旧解析路径：
// Emby 详情页缺 People 只是少一块内容，不该让整条请求失败。
func (e *EmbyService) storeMediaPeople(ctx context.Context, m *model.Media) []model.EmbyPerson {
	if e == nil || e.personQuery == nil || m == nil || strings.TrimSpace(m.ID) == "" {
		return nil
	}
	views, err := e.personQuery.PeopleForMedia(ctx, m.ID)
	if err != nil {
		if e.log != nil {
			e.log.Debug("读取本地演职员失败", zap.String("media_id", m.ID), zap.Error(err))
		}
		return nil
	}
	if len(views) == 0 {
		return nil
	}
	return embyPeopleFromMediaViews(views)
}

// peoplePayload 返回条目的 People：优先本地库，没有落库数据时回退 TMDb / NFO。
//
// 返回值类型故意是 any：两条路径分别给出 []model.EmbyPerson 与 []map[string]any，
// 两者序列化后的形状一致，调用方只负责塞进 payload。
func (e *EmbyService) peoplePayload(ctx context.Context, m *model.Media) any {
	if people := e.storeMediaPeople(ctx, m); len(people) > 0 {
		return people
	}
	return e.resolveMediaPeople(ctx, m)
}

// Persons 实现 Emby 的 GET /Persons：分页列出人员，支持 SearchTerm 模糊匹配。
//
// 客户端常用它做「搜索演员」和详情页的演职人员跳转；列表里只给简介摘要，
// 完整传记留给 /Persons/{Name}。
func (e *EmbyService) Persons(ctx context.Context, searchTerm string, startIndex, limit int) (map[string]any, error) {
	if e == nil || e.personQuery == nil {
		return map[string]any{"Items": []model.EmbyPersonInfo{}, "TotalRecordCount": int64(0), "StartIndex": 0}, nil
	}
	if limit <= 0 {
		limit = 50
	}
	if limit > 200 {
		limit = 200
	}
	if startIndex < 0 {
		startIndex = 0
	}
	views, total, err := e.personQuery.Search(ctx, searchTerm, startIndex, limit)
	if err != nil {
		return nil, err
	}
	items := make([]model.EmbyPersonInfo, 0, len(views))
	for _, view := range views {
		items = append(items, model.EmbyPersonInfo{
			Id:              view.ID,
			Name:            view.Name,
			Type:            "Person",
			PrimaryImageTag: embyPersonImageTag(view.ProfileURL),
			Overview:        summarizePersonOverview(view.Overview),
		})
	}
	return map[string]any{
		"Items":            items,
		"TotalRecordCount": total,
		"StartIndex":       startIndex,
	}, nil
}

// PersonInfo 实现 Emby 的 GET /Persons/{Name}：按 id 或显示名称取一个人。
//
// 未找到返回 (nil, nil)，由 handler 决定 404；这里不构造空对象，避免客户端
// 把空 Person 当成真实条目缓存下来。
func (e *EmbyService) PersonInfo(ctx context.Context, idOrName string) (*model.EmbyPersonInfo, error) {
	if e == nil || e.personQuery == nil {
		return nil, nil
	}
	key := strings.TrimSpace(idOrName)
	if key == "" {
		return nil, nil
	}
	view, err := e.personQuery.Person(ctx, key)
	if err != nil {
		return nil, err
	}
	if view == nil {
		if view, err = e.personQuery.PersonByName(ctx, key); err != nil {
			return nil, err
		}
	}
	if view == nil {
		return nil, nil
	}
	return &model.EmbyPersonInfo{
		Id:              view.ID,
		Name:            view.Name,
		Type:            "Person",
		PrimaryImageTag: embyPersonImageTag(view.ProfileURL),
		Overview:        view.Overview,
		BirthDate:       view.Birthday,
		PlaceOfBirth:    view.PlaceOfBirth,
	}, nil
}

// PersonPrimaryImageURL 返回人员头像的来源地址，查不到返回空串。
//
// 路径参数既可能是本站人员 id，也可能是 Emby 客户端从 People 里取的显示名称，
// PersonQueryService.ProfileURL 已经两段都试过。
func (e *EmbyService) PersonPrimaryImageURL(ctx context.Context, idOrName string) string {
	if e == nil || e.personQuery == nil {
		return ""
	}
	return e.personQuery.ProfileURL(ctx, idOrName)
}
