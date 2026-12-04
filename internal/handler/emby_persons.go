package handler

import (
	"net/http"
	"strconv"

	"github.com/gin-gonic/gin"

	"github.com/truewhile/MeBox/internal/service"
)

// embyPersonsHandler 实现 Emby 的 GET /Persons。
//
// 支持 SearchTerm / StartIndex / Limit，返回 QueryResult 形状
// （{Items, TotalRecordCount, StartIndex}）。之前这里挂的是空实现，客户端
// 搜索演员时永远得到空列表；现在读本地 persons 表。
func embyPersonsHandler(svc *service.Container) gin.HandlerFunc {
	return func(c *gin.Context) {
		limit, _ := strconv.Atoi(embyFirstNonEmptyString(firstQueryValue(c, "Limit", "limit"), "50"))
		startIndex, _ := strconv.Atoi(embyFirstNonEmptyString(firstQueryValue(c, "StartIndex", "startIndex", "startindex"), "0"))
		// NameStartsWith 是 Emby 的另一种「按名字找演员」参数，与 SearchTerm 等价处理。
		searchTerm := firstQueryValue(c, "SearchTerm", "searchTerm", "searchterm", "NameStartsWith", "nameStartsWith")
		if svc == nil || svc.Emby == nil {
			c.JSON(http.StatusOK, gin.H{"Items": []any{}, "TotalRecordCount": 0, "StartIndex": 0})
			return
		}
		out, err := svc.Emby.Persons(c.Request.Context(), searchTerm, startIndex, limit)
		if err != nil {
			c.JSON(http.StatusInternalServerError, gin.H{"error": err.Error()})
			return
		}
		c.JSON(http.StatusOK, out)
	}
}

// embyPersonByNameHandler 实现 Emby 的 GET /Persons/{Name}。
//
// 未命中必须返回 404：返回空对象会让客户端把「没有这个人」缓存成一个人物，
// 之后详情页头部会显示一份空卡片。
func embyPersonByNameHandler(svc *service.Container) gin.HandlerFunc {
	return func(c *gin.Context) {
		if svc == nil || svc.Emby == nil {
			embyError(c, http.StatusNotFound, "person not found")
			return
		}
		info, err := svc.Emby.PersonInfo(c.Request.Context(), c.Param("name"))
		if err != nil {
			c.JSON(http.StatusInternalServerError, gin.H{"error": err.Error()})
			return
		}
		if info == nil {
			embyError(c, http.StatusNotFound, "person not found")
			return
		}
		c.JSON(http.StatusOK, info)
	}
}
