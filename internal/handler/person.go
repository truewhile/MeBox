package handler

import (
	"errors"
	"net/http"
	"strconv"
	"strings"

	"github.com/gin-gonic/gin"

	"github.com/truewhile/MeBox/internal/service"
)

// personListDefaultLimit / personListMaxLimit 限制 /api/persons 的单页条数。
//
// 上限是必须的：人员表最大、且列表项带简介，客户端一旦传 limit=100000
// 就会把整张表连同文本字段一起抽出来。
const (
	personListDefaultLimit = 24
	personListMaxLimit     = 200
)

// listPersonsHandler 处理 GET /api/persons?query=&page=1&limit=24。
func listPersonsHandler(svc *service.Container) gin.HandlerFunc {
	return func(c *gin.Context) {
		page := positiveQueryInt(c, "page", 1)
		limit := positiveQueryInt(c, "limit", personListDefaultLimit)
		if limit > personListMaxLimit {
			limit = personListMaxLimit
		}
		query := strings.TrimSpace(c.Query("query"))
		if svc.PersonQuery == nil {
			c.JSON(http.StatusOK, gin.H{"items": []service.PersonView{}, "total": 0, "page": page, "page_size": limit})
			return
		}
		items, total, err := svc.PersonQuery.Search(c.Request.Context(), query, (page-1)*limit, limit)
		if err != nil {
			writeInternalOrCanceled(c, err)
			return
		}
		if items == nil {
			items = []service.PersonView{}
		}
		c.JSON(http.StatusOK, gin.H{
			"items":     items,
			"total":     total,
			"page":      page,
			"page_size": limit,
		})
	}
}

// getPersonHandler 处理 GET /api/persons/:id，返回人员详情与作品表。
func getPersonHandler(svc *service.Container) gin.HandlerFunc {
	return func(c *gin.Context) {
		if svc.PersonQuery == nil {
			c.JSON(http.StatusNotFound, gin.H{"error": "person not found"})
			return
		}
		detail, err := svc.PersonQuery.Detail(c.Request.Context(), c.Param("id"))
		if err != nil {
			writeInternalOrCanceled(c, err)
			return
		}
		if detail == nil {
			c.JSON(http.StatusNotFound, gin.H{"error": "person not found"})
			return
		}
		c.JSON(http.StatusOK, detail)
	}
}

// personImageHandler 处理 GET /api/persons/:id/image，代理人员头像。
//
// 没有头像时返回 404 而不是占位图：前端会降级到首字母头像，给占位图反而
// 会让页面显示一张空白方块。图片走 ImageProxy，远程地址的缓存、体积限制、
// 防盗链白名单都与全站其余图片一致。
func personImageHandler(svc *service.Container) gin.HandlerFunc {
	return func(c *gin.Context) {
		raw := ""
		if svc.PersonQuery != nil {
			raw = svc.PersonQuery.ProfileURL(c.Request.Context(), c.Param("id"))
		}
		if raw != "" && svc.ImageProxy != nil {
			if err := svc.ImageProxy.Serve(c.Request.Context(), c.Writer, c.Request, raw); err == nil {
				return
			}
			// 远程地址非法或取不到时继续往下走本地兜底，别直接判死。
		}
		// 本地兜底：MeBox 的人员大多只有名字、没有 profile_url。配置了
		// media.person_avatar_dir（例如指向另一台 Emby 的 metadata/people）时，
		// 先按 tmdb id、再按「名字-tmdb-」/裸名字到该目录里找头像；默认不启用，
		// 不猜任何路径。id 与原名都取自这次已经查出来的 person 行，不再额外查库。
		avatarDir := ""
		if svc.Cfg != nil {
			avatarDir = svc.Cfg.Media.PersonAvatarDir
		}
		if avatarDir != "" && svc.PersonQuery != nil {
			if person, err := svc.PersonQuery.Person(c.Request.Context(), c.Param("id")); err == nil && person != nil {
				if path := service.PersonLocalImagePath(avatarDir, person.Name, person.TMDBPersonID, person.OriginalName); path != "" {
					c.Header("Cache-Control", "public, max-age=86400")
					c.File(path)
					return
				}
			}
		}
		// AbortWithStatus 会立刻写出响应头：<img> 拿到的是干净的 404，
		// 而不是继续走后面的中间件。
		c.AbortWithStatus(http.StatusNotFound)
	}
}

// refreshMediaPeopleHandler 处理 POST /api/media/:id/people/refresh。
//
// 同步执行一次「采集演职员 + 补前 20 人简介」，返回真实落库统计：运维核对人员页
// 为什么是空的时，一次调用就能把数据补齐，不用去翻扫描/刮削日志。
// 未知 id → 404；没有 tm_db_id → 400（这条媒体根本没有可采集的来源）。
func refreshMediaPeopleHandler(svc *service.Container) gin.HandlerFunc {
	return func(c *gin.Context) {
		if svc.Scraper == nil {
			c.JSON(http.StatusServiceUnavailable, gin.H{"error": "scraper unavailable"})
			return
		}
		result, err := svc.Scraper.RefreshMediaPeople(c.Request.Context(), c.Param("id"))
		if err != nil {
			switch {
			case errors.Is(err, service.ErrMediaNotFound):
				c.JSON(http.StatusNotFound, gin.H{"error": "media not found"})
			case errors.Is(err, service.ErrMediaWithoutTMDbID):
				c.JSON(http.StatusBadRequest, gin.H{"error": "media has no tmdb id"})
			default:
				writeInternalOrCanceled(c, err)
			}
			return
		}
		c.JSON(http.StatusOK, gin.H{
			"synced":    result.Synced,
			"relations": result.Relations,
			"enriched":  result.Enriched,
		})
	}
}

// positiveQueryInt 读正整数查询参数，缺省或非法时用 fallback。
func positiveQueryInt(c *gin.Context, key string, fallback int) int {
	raw := strings.TrimSpace(c.Query(key))
	if raw == "" {
		return fallback
	}
	value, err := strconv.Atoi(raw)
	if err != nil || value <= 0 {
		return fallback
	}
	return value
}
