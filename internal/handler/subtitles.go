// Package handler — subtitle endpoints.
package handler

import (
	"bytes"
	"errors"
	"net/http"

	"github.com/gin-gonic/gin"

	"github.com/truewhile/MeBox/internal/service"
)

func listSubtitlesHandler(svc *service.Container) gin.HandlerFunc {
	return func(c *gin.Context) {
		id := c.Param("id")
		// 远程 Emby 条目的字幕挂在远程服务器上，必须向远程 Emby 查询；
		// 之前这里直接返回空数组，导致 mebox-app 这类走自有 API 的客户端
		// 永远看不到字幕（网页端和小幻影视走 Emby 协议，不受影响）。
		if svc.EmbyRemote != nil && service.IsEmbyRemoteID(id) {
			tracks, err := svc.EmbyRemote.RemoteSubtitleTracks(c.Request.Context(), id)
			if err != nil {
				// 之前这里静默吞成空数组，远程取字幕失败时完全看不出原因
				// （客户端只会显示「没有字幕」）。把真实原因回给调用方。
				c.JSON(http.StatusBadGateway, gin.H{"error": err.Error(), "tracks": []service.SubtitleTrack{}})
				return
			}
			if tracks == nil {
				tracks = []service.SubtitleTrack{}
			}
			c.JSON(http.StatusOK, gin.H{"tracks": tracks})
			return
		}
		var tracks []service.SubtitleTrack
		var err error
		if c.Query("include_embedded") == "true" {
			tracks, err = svc.Subtitle.Discover(c.Request.Context(), id)
		} else {
			tracks, err = svc.Subtitle.DiscoverExternalOnly(c.Request.Context(), id)
		}
		if err != nil {
			c.JSON(http.StatusNotFound, gin.H{"error": err.Error()})
			return
		}
		if tracks == nil {
			tracks = []service.SubtitleTrack{}
		}
		c.JSON(http.StatusOK, gin.H{"tracks": tracks})
	}
}

func serveASSSubtitleHandler(svc *service.Container) gin.HandlerFunc {
	return func(c *gin.Context) {
		path := c.Query("path")
		if path == "" {
			c.JSON(http.StatusBadRequest, gin.H{"error": "missing path"})
			return
		}
		c.Header("Content-Type", "text/plain; charset=utf-8")
		c.Header("Cache-Control", "no-cache, no-store, must-revalidate")
		// 远程 Emby 字幕：原样回源远程的 ASS 字节（libass 要的是原始文件，
		// 不能像本地路径那样走 /api/subtitles 的 WebVTT 转换）。
		if msid, index, codec, ok := service.DecodeRemoteSubtitlePath(path); ok {
			body, err := remoteSubtitleBytes(c, svc, msid, index, codec)
			if err != nil {
				c.JSON(http.StatusNotFound, gin.H{"error": err.Error()})
				return
			}
			c.Data(http.StatusOK, "text/plain; charset=utf-8", body)
			return
		}
		if err := svc.Subtitle.ServeASS(c.Request.Context(), c.Param("id"), path, c.Writer); err != nil {
			c.JSON(http.StatusNotFound, gin.H{"error": err.Error()})
			return
		}
	}
}

func serveSubtitleHandler(svc *service.Container) gin.HandlerFunc {
	return func(c *gin.Context) {
		path := c.Query("path")
		if path == "" {
			c.JSON(http.StatusBadRequest, gin.H{"error": "missing path"})
			return
		}
		// 远程 Emby 字幕：Path 是可解析的占位符，回源远程取字节并就地转成
		// WebVTT（浏览器 <track> 只认 WebVTT）。
		if msid, index, codec, ok := service.DecodeRemoteSubtitlePath(path); ok {
			body, err := remoteSubtitleBytes(c, svc, msid, index, codec)
			if err != nil {
				c.JSON(http.StatusNotFound, gin.H{"error": err.Error()})
				return
			}
			vtt, err := service.SubtitleToWebVTT(codec, body)
			if err != nil {
				c.JSON(http.StatusBadRequest, gin.H{"error": err.Error()})
				return
			}
			c.Header("Content-Type", "text/vtt; charset=utf-8")
			c.Header("Cache-Control", "no-cache, no-store, must-revalidate")
			c.String(http.StatusOK, vtt)
			return
		}
		c.Header("Content-Type", "text/vtt; charset=utf-8")
		c.Header("Cache-Control", "no-cache, no-store, must-revalidate")
		if err := svc.Subtitle.Serve(c.Request.Context(), c.Param("id"), path, c.Writer); err != nil {
			c.JSON(http.StatusNotFound, gin.H{"error": err.Error()})
			return
		}
	}
}

// remoteSubtitleBytes 从远程 Emby 拉一条字幕的原始字节。
func remoteSubtitleBytes(c *gin.Context, svc *service.Container, mediaSourceID, index, codec string) ([]byte, error) {
	if svc.EmbyRemote == nil {
		return nil, errors.New("remote subtitle unavailable")
	}
	var buf bytes.Buffer
	if err := svc.EmbyRemote.RemoteSubtitleRaw(
		c.Request.Context(), c.Param("id"), mediaSourceID, index, codec, &buf,
	); err != nil {
		return nil, err
	}
	return buf.Bytes(), nil
}
