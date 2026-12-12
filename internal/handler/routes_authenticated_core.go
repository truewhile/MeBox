package handler

import (
	"github.com/gin-gonic/gin"

	"github.com/truewhile/MeBox/internal/middleware"
	"github.com/truewhile/MeBox/internal/service"
)

func registerAuthedUserAndLicenseRoutes(authed *gin.RouterGroup, svc *service.Container) {
	authed.GET("/me", meHandler(svc))
	authed.PATCH("/me", updateProfileHandler(svc))
	authed.GET("/me/pinned-libraries", getPinnedLibrariesHandler(svc))
	authed.PUT("/me/pinned-libraries", setPinnedLibrariesHandler(svc))
	authed.GET("/me/library-tags", getLibraryTagsHandler(svc))
	authed.PUT("/me/library-tags", setLibraryTagsHandler(svc))
	authed.POST("/me/password", changePasswordHandler(svc))
	authed.POST("/me/logout", logoutHandler(svc))
	authed.GET("/me/temporary-password", temporaryPasswordHandler(svc))
	authed.POST("/me/temporary-password", temporaryPasswordHandler(svc))

	// 设备管理：路由挂在 /me 下，用户 ID 一律取自会话，天然只能管自己的设备。
	authed.GET("/me/devices", myDevicesHandler(svc))
	authed.POST("/me/devices/kick-all", myKickAllDevicesHandler(svc))
	authed.POST("/me/devices/:deviceID/kick", myKickDeviceHandler(svc))

	// Telegram 通知绑定：一次性码 + Bot /bind <code>。
	authed.GET("/me/telegram", getTelegramStatusHandler(svc))
	authed.POST("/me/telegram/bind-code", startTelegramBindHandler(svc))
	authed.DELETE("/me/telegram", unbindTelegramHandler(svc))

	authed.GET("/auth/permissions", getMyPermissionsHandler(svc))
}

func registerAuthedLibraryRoutes(authed *gin.RouterGroup, svc *service.Container) {
	authed.GET("/libraries", listLibrariesHandler(svc))
	authed.POST("/libraries", middleware.AdminRequired(), createLibraryHandler(svc))
	authed.GET("/libraries/:id", getLibraryHandler(svc))
	// 服务端生成的媒体库封面（成员海报拼图），Web / App / Emby 共用同一份。
	authed.GET("/libraries/:id/cover", libraryCoverHandler(svc))
	authed.HEAD("/libraries/:id/cover", libraryCoverHandler(svc))
	authed.PATCH("/libraries/:id", middleware.AdminRequired(), updateLibraryHandler(svc))
	authed.PUT("/libraries/reorder", middleware.AdminRequired(), reorderLibrariesHandler(svc))
	authed.DELETE("/libraries/:id", middleware.AdminRequired(), deleteLibraryHandler(svc))
	authed.GET("/libraries/:id/roots", middleware.AdminRequired(), listLibraryRootsHandler(svc))
	authed.POST("/libraries/:id/roots", middleware.AdminRequired(), createLibraryRootHandler(svc))
	authed.PATCH("/libraries/:id/roots/:root_id", middleware.AdminRequired(), updateLibraryRootHandler(svc))
	authed.DELETE("/libraries/:id/roots/:root_id", middleware.AdminRequired(), deleteLibraryRootHandler(svc))
	authed.POST("/libraries/:id/roots/:root_id/scan", middleware.AdminRequired(), scanLibraryRootHandler(svc))
	authed.POST("/libraries/:id/scan", middleware.AdminRequired(), scanLibraryHandler(svc))
	authed.POST("/libraries/:id/scrape", middleware.AdminRequired(), scrapeLibraryHandler(svc))

	authed.GET("/libraries/:id/media", listMediaHandler(svc))
	authed.GET("/libraries/:id/facets", libraryFacetsHandler(svc))
	authed.GET("/libraries/:id/random", libraryRandomHandler(svc))
	authed.GET("/libraries/:id/series", listLibrarySeriesHandler(svc))
	authed.GET("/libraries/:id/series/episodes", listLibrarySeriesEpisodesHandler(svc))
	authed.GET("/libraries/:id/seasons", listSeasonsHandler(svc))
}

func registerAuthedMediaRoutes(authed *gin.RouterGroup, svc *service.Container) {
	authed.GET("/media/:id", getMediaHandler(svc))
	authed.GET("/media/:id/episodes", listMediaEpisodesHandler(svc))
	authed.GET("/media/:id/playback", mediaPlaybackInfoHandler(svc))
	authed.POST("/media/:id/transcode", mediaTranscodeHandler(svc))
	authed.GET("/media", searchMediaHandler(svc))
	authed.PATCH("/media/:id/metadata", middleware.AdminRequired(), updateMediaMetadataHandler(svc))
	authed.POST("/media/:id/scrape", middleware.AdminRequired(), scrapeOneHandler(svc))
	authed.GET("/media/:id/scrape/search", middleware.AdminRequired(), manualScrapeSearchHandler(svc))
	authed.POST("/media/:id/scrape/apply", middleware.AdminRequired(), manualScrapeApplyOneHandler(svc))
	authed.POST("/media/scrape/apply", middleware.AdminRequired(), manualScrapeApplyBatchHandler(svc))
	authed.POST("/media/:id/probe", middleware.AdminRequired(), reprobeHandler(svc))
	authed.DELETE("/media/:id", middleware.AdminRequired(), deleteMediaHandler(svc))
	authed.GET("/media/:id/subtitles", listSubtitlesHandler(svc))
	// 剧照墙：列目录里的 extrafanart / <stem>-fanart.jpg，再按 index 流式取图。
	authed.GET("/media/:id/photos", listMediaPhotosHandler(svc))
	authed.GET("/media/:id/photos/:index", mediaPhotoHandler(svc))
	authed.GET("/subtitles/:id", serveSubtitleHandler(svc))
	authed.GET("/subtitles/:id/ass", serveASSSubtitleHandler(svc))
	authed.POST("/media/:id/nfo", middleware.AdminRequired(), exportNFOHandler(svc))
	// 人员采集运维入口：同步跑一次演职员采集 + 简介补全，返回落库统计。
	authed.POST("/media/:id/people/refresh", middleware.AdminRequired(), refreshMediaPeopleHandler(svc))
	authed.POST("/libraries/:id/nfo", middleware.AdminRequired(), exportLibraryNFOHandler(svc))
	registerAuthedPersonRoutes(authed, svc)
}

// registerAuthedPersonRoutes 挂人员查询接口（persons / media_people 的读接口）。
//
// 与媒体接口同一组鉴权：人员页从媒体详情跳进来，不应出现「能看片不能看演员」
// 的权限断层。头像单独一个路由，前端 <img> 直接引用。
func registerAuthedPersonRoutes(authed *gin.RouterGroup, svc *service.Container) {
	authed.GET("/persons", listPersonsHandler(svc))
	authed.GET("/persons/:id", getPersonHandler(svc))
	authed.GET("/persons/:id/image", personImageHandler(svc))
	authed.HEAD("/persons/:id/image", personImageHandler(svc))
}

func registerAuthedPlaybackAndProxyRoutes(authed *gin.RouterGroup, svc *service.Container) {
	authed.GET("/stream/:id", streamHandler(svc))
	authed.HEAD("/stream/:id", streamHandler(svc))
	authed.GET("/hls/:id/index.m3u8", hlsPlaylistHandler(svc))
	authed.GET("/hls/:id/:seg", hlsSegmentHandler(svc))
	authed.DELETE("/hls/:id", stopTranscodeHandler(svc))
	authed.GET("/cloud115/media/:id/master.m3u8", cloud115HLSMasterHandler(svc))
	authed.HEAD("/cloud115/media/:id/master.m3u8", cloud115HLSMasterHandler(svc))
	authed.GET("/cloud115/hls/:session/:key", cloud115HLSSessionHandler(svc))
	authed.HEAD("/cloud115/hls/:session/:key", cloud115HLSSessionHandler(svc))

	authed.GET("/img", imageProxyHandler(svc))
}

func registerAuthedCollectionRoutes(authed *gin.RouterGroup, svc *service.Container) {
	authed.GET("/history", recentHistoryHandler(svc))
	authed.POST("/history", recordProgressHandler(svc))

	authed.GET("/favourites", listFavouritesHandler(svc))
	authed.POST("/favourites/:id", toggleFavouriteHandler(svc))

	authed.GET("/storage", storageBreakdownHandler(svc))

	authed.GET("/playlists", listPlaylistsHandler(svc))
	authed.POST("/playlists", createPlaylistHandler(svc))
	authed.GET("/playlists/:id", getPlaylistHandler(svc))
	authed.POST("/playlists/:id/items", addPlaylistItemHandler(svc))
	authed.DELETE("/playlists/:id/items/:media_id", removePlaylistItemHandler(svc))
	authed.DELETE("/playlists/:id", deletePlaylistHandler(svc))
}
