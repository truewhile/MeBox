package service

import (
	"strings"
	"testing"

	"github.com/truewhile/MeBox/internal/model"
)

// rewriteSubtitleDeliveryURLs 只应改动字幕轨道的 DeliveryUrl，其余媒体流不动，
// 且改写结果必须是 MeBox 自己的路由
// /Videos/{encoded}/{mediaSourceId}/Subtitles/{index}/Stream.{ext}。
func TestRewriteSubtitleDeliveryURLsProxyMode(t *testing.T) {
	src := map[string]any{
		"Id": "ms-9",
		"MediaStreams": []any{
			map[string]any{"Type": "Video", "DeliveryUrl": "/Videos/x/stream"},
			map[string]any{"Type": "Audio", "DeliveryUrl": "/Videos/x/stream"},
			map[string]any{"Type": "Subtitle", "DeliveryUrl": "/Videos/item-1/ms-9/Subtitles/2/Stream.srt"},
		},
	}
	rewriteSubtitleDeliveryURLs(src, "embyremote~acct-1~item-1")
	streams := src["MediaStreams"].([]any)
	if got := streams[0].(map[string]any)["DeliveryUrl"]; got != "/Videos/x/stream" {
		t.Fatalf("video DeliveryUrl must stay, got %v", got)
	}
	want := "/Videos/embyremote~acct-1~item-1/ms-9/Subtitles/2/Stream.srt"
	if got := streams[2].(map[string]any)["DeliveryUrl"]; got != want {
		t.Fatalf("subtitle DeliveryUrl = %v, want %v", got, want)
	}
}

// 直连模式同样只下发站内相对路径：客户端把它拼在「基址 + /emby」后面，
// 绝对地址会被拼成 /embyhttps://... 并最终 404。
func TestRewriteSubtitleDeliveryURLsDirectModeStaysRelative(t *testing.T) {
	src := map[string]any{
		"Id": "ms-9",
		"MediaStreams": []any{
			map[string]any{"Type": "Subtitle", "DeliveryUrl": "/Videos/item-1/ms-9/Subtitles/1/Stream.ass"},
		},
	}
	rewriteSubtitleDeliveryURLs(src, "embyremote~acct-1~item-1")
	streams := src["MediaStreams"].([]any)
	want := "/Videos/embyremote~acct-1~item-1/ms-9/Subtitles/1/Stream.ass"
	if got := streams[0].(map[string]any)["DeliveryUrl"]; got != want {
		t.Fatalf("subtitle DeliveryUrl = %v, want %v", got, want)
	}
}

func TestRewriteSubtitleDeliveryURLsFallsBackIndexOne(t *testing.T) {
	src := map[string]any{
		"Id": "ms-9",
		"MediaStreams": []any{
			map[string]any{"Type": "Subtitle", "DeliveryUrl": "custom/url"},
		},
	}
	rewriteSubtitleDeliveryURLs(src, "embyremote~acct-1~item-1")
	streams := src["MediaStreams"].([]any)
	want := "/Videos/embyremote~acct-1~item-1/ms-9/Subtitles/1/Stream"
	if got := streams[0].(map[string]any)["DeliveryUrl"]; got != want {
		t.Fatalf("subtitle DeliveryUrl = %v, want %v", got, want)
	}
}

// DirectStreamUrl 必须是站内相对路径，且带上 MediaSourceId。
//
// Emby 客户端（Tsukimi 等）把它直接拼在「服务器基址 + /emby」后面，不解析
// scheme。历史上直连模式下发的是远程绝对 URL，客户端拼出
// /embyhttps://default.cdn.bgp.yt/... 后被前端 SPA 兜底返回 index.html，
// 用户看到的就是「播放失败 · HTTP 404」。
func TestRewritePlayURLsStaysRelativeInDirectMode(t *testing.T) {
	r := &EmbyRemoteService{}
	mount := &model.EmbyMount{Base: model.Base{ID: "mount-1"}, ProxyPlay: false}
	payload := map[string]any{
		"MediaSources": []any{
			map[string]any{
				"Id": "mediasource_98237",
				"MediaStreams": []any{
					map[string]any{"Type": "Video", "DeliveryUrl": "/Videos/97388/stream"},
					map[string]any{"Type": "Subtitle", "DeliveryUrl": "/Videos/97388/mediasource_98237/Subtitles/2/Stream.ass"},
				},
			},
		},
	}
	r.rewritePlayURLs(payload, mount, &EmbyRemoteConfig{BaseURL: "https://remote.example", Token: "tok"}, "97388")

	src := payload["MediaSources"].([]any)[0].(map[string]any)
	got, _ := src["DirectStreamUrl"].(string)
	want := "/Videos/embyremote~mount-1~97388/stream?MediaSourceId=mediasource_98237"
	if got != want {
		t.Fatalf("DirectStreamUrl = %q, want %q", got, want)
	}
	if strings.Contains(got, "://") {
		t.Fatalf("DirectStreamUrl must stay relative, got %q", got)
	}
	streams := src["MediaStreams"].([]any)
	sub := streams[1].(map[string]any)["DeliveryUrl"]
	if strings.Contains(sub.(string), "://") {
		t.Fatalf("subtitle DeliveryUrl must stay relative, got %v", sub)
	}
}

// 代理模式下播放地址同样只下发站内路径（由 handler 反代取流）。
func TestRewritePlayURLsStaysRelativeInProxyMode(t *testing.T) {
	r := &EmbyRemoteService{}
	mount := &model.EmbyMount{Base: model.Base{ID: "mount-1"}, ProxyPlay: true}
	payload := map[string]any{
		"MediaSources": []any{
			map[string]any{"Id": "mediasource_1"},
		},
	}
	r.rewritePlayURLs(payload, mount, &EmbyRemoteConfig{BaseURL: "https://remote.example", Token: "tok"}, "222987")
	src := payload["MediaSources"].([]any)[0].(map[string]any)
	want := "/Videos/embyremote~mount-1~222987/stream?MediaSourceId=mediasource_1"
	if got := src["DirectStreamUrl"].(string); got != want {
		t.Fatalf("DirectStreamUrl = %q, want %q", got, want)
	}
}

func TestMapRemoteItemToMediaExtractsCodecsAndContainer(t *testing.T) {
	r := &EmbyRemoteService{}
	item := map[string]any{
		"Id":        "item-100",
		"Name":      "Test Movie",
		"Container": "mkv",
		"MediaStreams": []any{
			map[string]any{
				"Type":   "Video",
				"Codec":  "h264",
				"Width":  1920,
				"Height": 1080,
			},
			map[string]any{
				"Type":  "Audio",
				"Codec": "aac",
			},
		},
		"MediaSources": []any{
			map[string]any{
				"Container": "mkv",
				"Size":      int64(104857600),
			},
		},
	}
	media := r.MapRemoteItemToMedia(t.Context(), nil, &model.StrmAccount{Base: model.Base{ID: "acct-1"}}, &EmbyRemoteConfig{}, item)
	if media.Container != "mkv" {
		t.Fatalf("media.Container = %v, want mkv", media.Container)
	}
	if media.VideoCodec != "h264" {
		t.Fatalf("media.VideoCodec = %v, want h264", media.VideoCodec)
	}
	if media.AudioCodec != "aac" {
		t.Fatalf("media.AudioCodec = %v, want aac", media.AudioCodec)
	}
	if media.Width != 1920 || media.Height != 1080 {
		t.Fatalf("resolution = %dx%d, want 1920x1080", media.Width, media.Height)
	}
	if media.SizeBytes != 104857600 {
		t.Fatalf("size = %d, want 104857600", media.SizeBytes)
	}
}
