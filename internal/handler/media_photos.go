package handler

import (
	"fmt"
	"net/http"
	"net/url"
	"os"
	"strconv"
	"strings"

	"github.com/gin-gonic/gin"

	"github.com/truewhile/MeBox/internal/model"
	"github.com/truewhile/MeBox/internal/service"
)

// mediaPhotoItem 是详情页剧照墙的一项：磁盘上的文件名 + 可直接喂给 <img> 的
// 同源地址（带上 index，客户端不需要知道磁盘布局）。
type mediaPhotoItem struct {
	Name    string `json:"name"`
	URL     string `json:"url"`
	Version string `json:"version,omitempty"`
}

// listMediaPhotosHandler 处理 GET /api/media/:id/photos。
//
// 数据来源是媒体文件所在目录的 extrafanart/*.jpg，外加同目录
// <stem>-fanart.jpg（排在第一位）。目录不存在 / 没有剧照都返回空数组，
// 不是 500：剧照属于展示增强，缺了不该让详情页报错。
func listMediaPhotosHandler(svc *service.Container) gin.HandlerFunc {
	return func(c *gin.Context) {
		media, ok := loadMediaForPhotos(c, svc)
		if !ok {
			return
		}
		files := service.MediaPhotoFiles(media.Path)
		items := make([]mediaPhotoItem, 0, len(files))
		for i, file := range files {
			items = append(items, mediaPhotoItem{
				Name:    file.Name,
				URL:     fmt.Sprintf("/api/media/%s/photos/%d", url.PathEscape(media.ID), i),
				Version: file.Version,
			})
		}
		c.JSON(http.StatusOK, gin.H{"items": items})
	}
}

// mediaPhotoHandler 处理 GET /api/media/:id/photos/:index，直接流式返回剧照字节。
//
// index 只能落在 listMediaPhotosHandler 列出来的那几个文件里：列表是每次请求
// 现算的，客户端传进来的 index 只做整数解析 + 下标校验，从不参与拼路径，
// 因此 ../ 之类的穿越写法在 Atoi 这一步就被拒掉了。
func mediaPhotoHandler(svc *service.Container) gin.HandlerFunc {
	return func(c *gin.Context) {
		media, ok := loadMediaForPhotos(c, svc)
		if !ok {
			return
		}
		index, err := strconv.Atoi(strings.TrimSpace(c.Param("index")))
		if err != nil || index < 0 {
			c.JSON(http.StatusNotFound, gin.H{"error": "photo not found"})
			return
		}
		files := service.MediaPhotoFiles(media.Path)
		if index >= len(files) {
			c.JSON(http.StatusNotFound, gin.H{"error": "photo not found"})
			return
		}
		photo := files[index]
		if info, statErr := os.Stat(photo.Path); statErr != nil || !info.Mode().IsRegular() {
			c.JSON(http.StatusNotFound, gin.H{"error": "photo not found"})
			return
		}
		// 走统一图片代理：maxWidth/maxHeight/quality 会生效，剧照大图和缩略图
		// 不再下载原始 4K 文件；缓存键天然包含文件内容版本。
		if svc.ImageProxy != nil {
			if err := svc.ImageProxy.Serve(c.Request.Context(), c.Writer, c.Request, photo.Path); err == nil {
				return
			}
		}
		serveMediaPhoto(c, photo.Path)
	}
}

// loadMediaForPhotos 取出一条可见的媒体行；不可见与不存在一律 404（不泄露
// 「这个 id 存在但你看不到」）。
func loadMediaForPhotos(c *gin.Context, svc *service.Container) (*model.Media, bool) {
	if svc == nil || svc.Media == nil {
		c.JSON(http.StatusNotFound, gin.H{"error": "media not found"})
		return nil, false
	}
	id := strings.TrimSpace(c.Param("id"))
	if id == "" || service.IsEmbyRemoteID(id) {
		// 远程挂载条目没有本地目录，也就没有本地剧照。
		c.JSON(http.StatusNotFound, gin.H{"error": "media not found"})
		return nil, false
	}
	var media *model.Media
	var err error
	// 直接用仓储读单行：剧照接口每个请求都要过这一关（一次列表 + N 次取图），
	// 不需要 GetMedia 附带的库元数据那次额外查询。
	if svc.Repo != nil && svc.Repo.Media != nil {
		media, err = svc.Repo.Media.FindByID(c.Request.Context(), id)
	} else {
		media, err = svc.Media.GetMedia(c.Request.Context(), id)
	}
	if err != nil {
		writeInternalOrCanceled(c, err)
		return nil, false
	}
	if media == nil || !mediaVisibleForRequest(c, svc, media) {
		c.JSON(http.StatusNotFound, gin.H{"error": "media not found"})
		return nil, false
	}
	return media, true
}

// serveMediaPhoto 输出单张剧照。
//
// 缓存头与项目其余图片一致（ETag + 长缓存）：文件名与体积/修改时间一起算
// ETag，同一张图重复打开走 304，客户端换图（重扫出新剧照）也立刻失效。
// http.ServeContent 负责 Range 与 If-Modified-Since，播放器的预加载行为
// 与 /api/img 保持一致。
func serveMediaPhoto(c *gin.Context, path string) {
	file, err := os.Open(path)
	if err != nil {
		c.JSON(http.StatusNotFound, gin.H{"error": "photo not found"})
		return
	}
	defer func() { _ = file.Close() }()
	info, err := file.Stat()
	if err != nil || !info.Mode().IsRegular() {
		c.JSON(http.StatusNotFound, gin.H{"error": "photo not found"})
		return
	}
	etag := fmt.Sprintf(`"%x-%x"`, info.Size(), info.ModTime().UnixNano())
	c.Header("ETag", etag)
	c.Header("Cache-Control", "public, max-age=86400, stale-while-revalidate=604800")
	if match := strings.TrimSpace(c.GetHeader("If-None-Match")); match != "" && match == etag {
		c.Status(http.StatusNotModified)
		return
	}
	c.Header("Content-Type", "image/jpeg")
	http.ServeContent(c.Writer, c.Request, info.Name(), info.ModTime(), file)
}
