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

// 远程字幕的 Path 必须是可解析的占位符：网页播放器会拿它原样拼
// /api/subtitles/:id?path=<Path>，而远程 Path 在远程机器上本地读不到。
func TestRemoteSubtitlePathRoundTrip(t *testing.T) {
	path := EncodeRemoteSubtitlePath("mediasource_98237", 2, "ASS")
	msid, idx, codec, ok := DecodeRemoteSubtitlePath(path)
	if !ok {
		t.Fatalf("expected decodable placeholder, got %q", path)
	}
	if msid != "mediasource_98237" || idx != "2" || codec != "ass" {
		t.Fatalf("decoded = (%q,%q,%q), want (mediasource_98237,2,ass)", msid, idx, codec)
	}
}

// 本地字幕路径不能被误判成远程占位符。
func TestDecodeRemoteSubtitlePathRejectsLocalPaths(t *testing.T) {
	for _, p := range []string{
		"/mnt/webmnt2/anime/S1E01.chs.ass",
		"embedded:2",
		"",
		"embyremote-sub:broken",
	} {
		if _, _, _, ok := DecodeRemoteSubtitlePath(p); ok {
			t.Fatalf("path %q must not decode as remote subtitle", p)
		}
	}
}

// 远程字幕字节转 WebVTT：ASS 转出来必须带 WEBVTT 头且有 Dialogue 文本。
func TestSubtitleToWebVTTFromRemoteASS(t *testing.T) {
	raw := []byte("[Script Info]\r\nTitle: t\r\n\r\n[Events]\r\n" +
		"Format: Layer, Start, End, Style, Name, MarginL, MarginR, MarginV, Effect, Text\r\n" +
		"Dialogue: 0,0:00:01.00,0:00:02.00,Default,,0,0,0,,你好\r\n")
	out, err := SubtitleToWebVTT("ass", raw)
	if err != nil {
		t.Fatalf("SubtitleToWebVTT: %v", err)
	}
	if !strings.HasPrefix(out, "WEBVTT") {
		t.Fatalf("output must start with WEBVTT, got %q", out[:min(len(out), 20)])
	}
	if !strings.Contains(out, "你好") {
		t.Fatalf("output lost the dialogue text: %q", out)
	}
}

// 未知 codec 必须报错而不是静默返回空内容。
func TestSubtitleToWebVTTRejectsUnknownCodec(t *testing.T) {
	if _, err := SubtitleToWebVTT("pgs", []byte("x")); err == nil {
		t.Fatal("expected error for unsupported codec")
	}
}

// 远程条目详情里的字幕流必须被转成 SubtitleTrack，且 Path 是可解析占位符。
func TestRemoteSubtitleTracksFromDetailPayload(t *testing.T) {
	// 模拟 remoteMediaDetailRaw 交给 RemoteSubtitleTracks 的载荷（ID 已伪装）。
	out := map[string]any{
		"MediaSources": []any{
			map[string]any{
				"Id": "mediasource_98237",
				"MediaStreams": []any{
					map[string]any{"Type": "Video", "Index": 0},
					map[string]any{"Type": "Audio", "Index": 1},
					map[string]any{
						"Type": "Subtitle", "Index": 2, "Codec": "ass",
						"IsExternal": true, "Language": "zh-CN",
						"DisplayTitle": "Chinese Simplified (ASS)",
					},
					map[string]any{
						// 内嵌字幕：不该出现在列表里。
						"Type": "Subtitle", "Index": 3, "Codec": "ass",
						"IsExternal": false, "Language": "jpn",
					},
				},
			},
		},
	}
	tracks := subtitleTracksFromRemoteDetail("embyremote~m1~97388", out)
	if len(tracks) != 1 {
		t.Fatalf("expected only the external track, got %d: %#v", len(tracks), tracks)
	}
	got := tracks[0]
	if got.Codec != "ass" || got.Lang != "zh-CN" || got.StreamIndex != 2 {
		t.Fatalf("unexpected track: %#v", got)
	}
	if got.Delivery != "ass" {
		t.Fatalf("ASS should keep libass delivery, got %q", got.Delivery)
	}
	msid, idx, codec, ok := DecodeRemoteSubtitlePath(got.Path)
	if !ok || msid != "mediasource_98237" || idx != "2" || codec != "ass" {
		t.Fatalf("Path placeholder malformed: %q -> (%q,%q,%q,%v)", got.Path, msid, idx, codec, ok)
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

// 远程 Emby 的 PlaybackInfo 不返回 DeliveryUrl（实测 bgp.yt 就是这样）。
// 字幕流仍然必须带上可取的地址 + DeliveryMethod=External，否则依赖
// DeliveryUrl 的客户端（Yamby 等）会把整条字幕轨判定为不可用、直接不列。
func TestRewriteSubtitleDeliveryURLsSynthesizesWhenRemoteOmitsIt(t *testing.T) {
	src := map[string]any{
		"Id": "mediasource_98237",
		"MediaStreams": []any{
			map[string]any{"Type": "Video", "Index": 0},
			// 完全照抄远程真实载荷：没有 DeliveryUrl / DeliveryMethod。
			map[string]any{
				"Type":       "Subtitle",
				"Index":      2,
				"Codec":      "ass",
				"Language":   "zh-CN",
				"IsExternal": true,
			},
		},
	}
	rewriteSubtitleDeliveryURLs(src, "embyremote~mount-1~97388")

	sub := src["MediaStreams"].([]any)[1].(map[string]any)
	want := "/Videos/embyremote~mount-1~97388/mediasource_98237/Subtitles/2/Stream.ass"
	if got := sub["DeliveryUrl"]; got != want {
		t.Fatalf("DeliveryUrl = %v, want %v", got, want)
	}
	if sub["DeliveryMethod"] != "External" {
		t.Fatalf("DeliveryMethod = %v, want External", sub["DeliveryMethod"])
	}
	// 视频轨不能被塞上字幕字段。
	if _, exists := src["MediaStreams"].([]any)[0].(map[string]any)["DeliveryUrl"]; exists {
		t.Fatal("video stream must not get a DeliveryUrl")
	}
}

// DeliveryUrl 里已有 index/扩展名时以它为准（远程某些实现会返回），
// 但改写后的地址必须落在 MeBox 自己的路由上。
func TestRewriteSubtitleDeliveryURLsPrefersOriginalIndexAndExt(t *testing.T) {
	src := map[string]any{
		"Id": "ms-1",
		"MediaStreams": []any{
			map[string]any{
				"Type":        "Subtitle",
				"Index":       7,
				"Codec":       "subrip",
				"DeliveryUrl": "/Videos/item-9/ms-1/Subtitles/5/Stream.srt",
			},
		},
	}
	rewriteSubtitleDeliveryURLs(src, "embyremote~mount-1~item-9")
	want := "/Videos/embyremote~mount-1~item-9/ms-1/Subtitles/5/Stream.srt"
	if got := src["MediaStreams"].([]any)[0].(map[string]any)["DeliveryUrl"]; got != want {
		t.Fatalf("DeliveryUrl = %v, want %v", got, want)
	}
}
