package service

import (
	"image"
	"image/jpeg"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"github.com/truewhile/MeBox/internal/model"
)

// 本地条目的图片标签必须是「内容指纹」。
//
// 旧行为：ImageTags.Primary / PrimaryImageTag 就等于条目 ID，海报文件换了标签
// 也不变，客户端（按 URL + tag 缓存）永远吃旧图，用户只能手动清缓存。
// 新行为：tag = 条目 ID + 海报源（绝对路径 + mtime + size）的短哈希。
// 同一张图 → tag 稳定；换图 → tag 变化。远程条目仍用远端 tag，不受影响。
//
// 本文件只用既有入口（itemPayload / seriesPayload / ImageInfos）断言，所以
// 「先红」是断言失败，不是编译失败。

// hasContentFingerprint 报告 tag 是否是「<条目ID>-<8 位十六进制>」形态。
func hasContentFingerprint(tag, id string) bool {
	prefix := id + "-"
	if !strings.HasPrefix(tag, prefix) {
		return false
	}
	suffix := strings.TrimPrefix(tag, prefix)
	if len(suffix) != 8 {
		return false
	}
	for _, c := range suffix {
		if !(c >= '0' && c <= '9' || c >= 'a' && c <= 'f') {
			return false
		}
	}
	return true
}

// TestMediaItemPayloadPrimaryImageTagFollowsPosterFile：本地海报的 tag 是内容
// 指纹，且 ImageTags.Primary 与 PrimaryImageTag 保持一致。
func TestMediaItemPayloadPrimaryImageTagFollowsPosterFile(t *testing.T) {
	svc := newTestEmbyService(t)
	lib := model.Library{Name: "电影", Path: "/media/movies", Type: "movie", Enabled: true}
	if err := svc.repo.Library.Create(t.Context(), &lib); err != nil {
		t.Fatalf("create library: %v", err)
	}
	poster := writeCoverTestImage(t, filepath.Join(t.TempDir(), "movie", "poster.jpg"), 1000, 1500)
	media := model.Media{Base: model.Base{ID: "tag-movie-1"}, LibraryID: lib.ID, Title: "有海报", Path: "/media/movies/m1.mkv", PosterURL: poster}
	if err := svc.repo.DB.Create(&media).Error; err != nil {
		t.Fatalf("create media: %v", err)
	}

	item := svc.itemPayload(t.Context(), &media, false, 0, false, true)
	tags, _ := item["ImageTags"].(map[string]string)
	if !hasContentFingerprint(tags["Primary"], media.ID) {
		t.Fatalf("ImageTags.Primary = %q, want %q + content fingerprint", tags["Primary"], media.ID)
	}
	if item["PrimaryImageTag"] != tags["Primary"] {
		t.Fatalf("PrimaryImageTag = %v, want same as ImageTags.Primary %q", item["PrimaryImageTag"], tags["Primary"])
	}

	// 同一张图连续两次 → 相同（客户端缓存有效）。
	again := svc.itemPayload(t.Context(), &media, false, 0, false, true)
	if got := again["PrimaryImageTag"]; got != tags["Primary"] {
		t.Fatalf("tag is not stable: %v != %q", got, tags["Primary"])
	}
}

// TestMediaItemPayloadOmitsPrimaryImageTagWithoutPoster：没有海报时不广告
// ImageTags.Primary，也不造 PrimaryImageTag（保持原语义）。
func TestMediaItemPayloadOmitsPrimaryImageTagWithoutPoster(t *testing.T) {
	svc := newTestEmbyService(t)
	lib := model.Library{Name: "电影", Path: "/media/movies", Type: "movie", Enabled: true}
	if err := svc.repo.Library.Create(t.Context(), &lib); err != nil {
		t.Fatalf("create library: %v", err)
	}
	media := model.Media{Base: model.Base{ID: "tag-no-art"}, LibraryID: lib.ID, Title: "无海报", Path: "/media/movies/no-art.mkv"}
	if err := svc.repo.DB.Create(&media).Error; err != nil {
		t.Fatalf("create media: %v", err)
	}

	item := svc.itemPayload(t.Context(), &media, false, 0, false, true)
	if tags, ok := item["ImageTags"].(map[string]string); ok {
		if primary, exists := tags["Primary"]; exists {
			t.Fatalf("item without artwork must not advertise ImageTags.Primary, got %q", primary)
		}
	}
	if _, ok := item["PrimaryImageTag"]; ok {
		t.Fatalf("item without artwork must not set PrimaryImageTag: %#v", item["PrimaryImageTag"])
	}
}

// TestImageInfosTagMatchesItemPayload：/Items/{id}/Images 报告的 ImageTag 必须
// 与条目 payload 一致，否则客户端会在两个端点之间反复重拉。
func TestImageInfosTagMatchesItemPayload(t *testing.T) {
	svc := newTestEmbyService(t)
	lib := model.Library{Name: "电影", Path: "/media/movies", Type: "movie", Enabled: true}
	if err := svc.repo.Library.Create(t.Context(), &lib); err != nil {
		t.Fatalf("create library: %v", err)
	}
	poster := writeCoverTestImage(t, filepath.Join(t.TempDir(), "movie", "poster.jpg"), 1000, 1500)
	media := model.Media{Base: model.Base{ID: "tag-movie-2"}, LibraryID: lib.ID, Title: "有海报", Path: "/media/movies/m2.mkv", PosterURL: poster}
	if err := svc.repo.DB.Create(&media).Error; err != nil {
		t.Fatalf("create media: %v", err)
	}

	item := svc.itemPayload(t.Context(), &media, false, 0, false, true)
	want, _ := item["ImageTags"].(map[string]string)["Primary"]
	infos := svc.ImageInfos(t.Context(), media.ID)
	if len(infos) == 0 {
		t.Fatalf("ImageInfos returned nothing for %s", media.ID)
	}
	var primary string
	for _, info := range infos {
		if info["ImageType"] == "Primary" {
			primary, _ = info["ImageTag"].(string)
		}
	}
	if primary != want {
		t.Fatalf("ImageInfos Primary ImageTag = %q, want item payload tag %q", primary, want)
	}
}

// TestSeriesPayloadPrimaryTagFollowsRootPoster：整部剧的 tag 跟随剧根竖版海报
// （seriesGroupRootPoster 选出的那张），不是恒定的系列 ID。
func TestSeriesPayloadPrimaryTagFollowsRootPoster(t *testing.T) {
	svc := newTestEmbyService(t)
	lib := newCoverTestLibrary(t, svc, "tv")
	root := filepath.Join(t.TempDir(), "示例番剧 (2024)")
	rootPoster := writeCoverTestImage(t, filepath.Join(root, "poster.jpg"), 1000, 1500)

	rows := make([]model.Media, 0, 2)
	for _, episode := range []int{1, 2} {
		still := writeCoverTestImage(t, filepath.Join(root, "Season 1", "示例番剧 - S01E01.jpg"), 1920, 1080)
		rows = append(rows, createCoverTestEpisode(t, svc, lib,
			filepath.Join(root, "Season 1", "示例番剧 - S01E01.mkv"), still, 1, episode))
	}

	group := singleSeriesGroup(t, svc, rows)
	if group.PosterURL != rootPoster {
		t.Fatalf("series poster = %q, want root poster %q", group.PosterURL, rootPoster)
	}
	payload := svc.seriesPayload(group)
	tags, _ := payload["ImageTags"].(map[string]string)
	primary := tags["Primary"]
	if primary == group.ID || primary == group.ID+embyVirtualPrimaryTagSuffix {
		t.Fatalf("series ImageTags.Primary = %q, want a content fingerprint suffix", primary)
	}
	if !strings.HasPrefix(primary, group.ID) {
		t.Fatalf("series ImageTags.Primary = %q, want %q prefix", primary, group.ID)
	}
	if payload["PrimaryImageTag"] != primary {
		t.Fatalf("series PrimaryImageTag = %v, want %q", payload["PrimaryImageTag"], primary)
	}
}

// TestEpisodeSeriesPrimaryImageTagFollowsSeriesPoster：分集 payload 里的
// SeriesPrimaryImageTag 跟随 Series 海报（本地文件时是内容指纹）。
func TestEpisodeSeriesPrimaryImageTagFollowsSeriesPoster(t *testing.T) {
	svc := newTestEmbyService(t)
	lib := model.Library{Name: "电视剧", Path: "/media/tv", Type: "tv", Enabled: true}
	if err := svc.repo.Library.Create(t.Context(), &lib); err != nil {
		t.Fatalf("create library: %v", err)
	}
	poster := writeCoverTestImage(t, filepath.Join(t.TempDir(), "drama", "poster.jpg"), 1000, 1500)
	series := model.Series{LibraryID: lib.ID, Title: "测试剧", PosterURL: poster}
	series.ID = "tag-series-1"
	if err := svc.repo.DB.Create(&series).Error; err != nil {
		t.Fatalf("create series: %v", err)
	}
	episode := model.Media{
		Base:       model.Base{ID: "tag-ep-1"},
		LibraryID:  lib.ID,
		SeriesID:   series.ID,
		Title:      "测试剧 第 1 集",
		Path:       "/media/tv/测试剧/Season 1/S01E01.mkv",
		SeasonNum:  1,
		EpisodeNum: 1,
		PosterURL:  writeCoverTestImage(t, filepath.Join(t.TempDir(), "still.jpg"), 1920, 1080),
	}
	if err := svc.repo.DB.Create(&episode).Error; err != nil {
		t.Fatalf("create episode: %v", err)
	}

	item := svc.itemPayload(t.Context(), &episode, false, 0, false, true)
	tag, _ := item["SeriesPrimaryImageTag"].(string)
	if !hasContentFingerprint(tag, series.ID) {
		t.Fatalf("SeriesPrimaryImageTag = %q, want %q + content fingerprint", tag, series.ID)
	}
}

// TestRemoteItemImageTagStaysRemote：远程条目的 ImageTag 仍用远端记录值。
func TestRemoteItemImageTagStaysRemote(t *testing.T) {
	remote, mount, acct := newImageTagTestService(t)
	svc := newTestEmbyService(t).SetEmbyRemote(remote)
	remote.rememberRemoteImageTags(acct.ID, map[string]any{
		"Id":        "movie-remote-1",
		"ImageTags": map[string]any{"Primary": "remote-primary-tag"},
	})
	encoded := EncodeEmbyRemoteID(mount.ID, "movie-remote-1")

	infos := svc.ImageInfos(t.Context(), encoded)
	var primary string
	for _, info := range infos {
		if info["ImageType"] == "Primary" {
			primary, _ = info["ImageTag"].(string)
		}
	}
	if primary != "remote-primary-tag" {
		t.Fatalf("remote ImageTag = %q, want remote-primary-tag", primary)
	}
}

// BenchmarkArtworkContentTagWarm 测热路径（缓存命中）单条开销：一页 100 条时
// 这个值 ×100 就是列表请求的额外成本。
func BenchmarkArtworkContentTagWarm(b *testing.B) {
	path := writeBenchPoster(b)
	artworkContentTag("media-1", path)
	b.ResetTimer()
	for i := 0; i < b.N; i++ {
		_ = artworkContentTag("media-1", path)
	}
}

// BenchmarkArtworkContentTagCold 测冷路径（缓存未命中：Abs + Stat + sha256）
// 单条开销，即列表首次请求要为每条付的代价。
func BenchmarkArtworkContentTagCold(b *testing.B) {
	path := writeBenchPoster(b)
	b.ResetTimer()
	for i := 0; i < b.N; i++ {
		resetArtworkTagCache()
		_ = artworkContentTag("media-1", path)
	}
}

func writeBenchPoster(b *testing.B) string {
	b.Helper()
	path := filepath.Join(b.TempDir(), "poster.jpg")
	file, err := os.Create(path)
	if err != nil {
		b.Fatalf("create image: %v", err)
	}
	if err := jpeg.Encode(file, image.NewRGBA(image.Rect(0, 0, 1000, 1500)), &jpeg.Options{Quality: 60}); err != nil {
		_ = file.Close()
		b.Fatalf("encode image: %v", err)
	}
	if err := file.Close(); err != nil {
		b.Fatalf("close image: %v", err)
	}
	resetArtworkTagCache()
	if tag := artworkContentTag("media-1", path); tag == "media-1" {
		b.Fatalf("expected a content fingerprint, got %q", tag)
	}
	return path
}

// resetArtworkTagCache 清空内容指纹缓存，让下一次调用重新读文件元数据。
func resetArtworkTagCache() {
	artworkTagCache.mu.Lock()
	artworkTagCache.items = make(map[string]artworkTagEntry)
	artworkTagCache.mu.Unlock()
}

// newTaggedMedia 造一条带海报文件的电影记录。
func newTaggedMedia(t *testing.T, svc *EmbyService, lib model.Library, id, posterPath string) model.Media {
	t.Helper()
	media := model.Media{
		Base:      model.Base{ID: id},
		LibraryID: lib.ID,
		Title:     "测试影片",
		Path:      "/media/movies/" + id + ".mkv",
		PosterURL: posterPath,
	}
	if err := svc.repo.DB.Create(&media).Error; err != nil {
		t.Fatalf("create media: %v", err)
	}
	return media
}

// TestArtworkTagStableThenChangesAfterReplacement：同一张图两次取值相同；
// 文件被替换（内容 + mtime 都变）后 tag 变化；再取一次仍然稳定。
func TestArtworkTagStableThenChangesAfterReplacement(t *testing.T) {
	resetArtworkTagCache()
	svc := newTestEmbyService(t)
	lib := model.Library{Name: "电影", Path: "/media/movies", Type: "movie", Enabled: true}
	if err := svc.repo.Library.Create(t.Context(), &lib); err != nil {
		t.Fatalf("create library: %v", err)
	}
	poster := writeCoverTestImage(t, filepath.Join(t.TempDir(), "movie", "poster.jpg"), 1000, 1500)
	media := newTaggedMedia(t, svc, lib, "tag-replace-1", poster)

	first := svc.itemPayload(t.Context(), &media, false, 0, false, true)["PrimaryImageTag"]
	second := svc.itemPayload(t.Context(), &media, false, 0, false, true)["PrimaryImageTag"]
	if first != second {
		t.Fatalf("tag must be stable for an unchanged file: %v != %v", first, second)
	}

	writeCoverTestImage(t, poster, 1400, 2100)
	bumped := time.Now().Add(2 * time.Minute)
	if err := os.Chtimes(poster, bumped, bumped); err != nil {
		t.Fatalf("chtimes: %v", err)
	}
	resetArtworkTagCache()
	replaced := svc.itemPayload(t.Context(), &media, false, 0, false, true)["PrimaryImageTag"]
	if replaced == first {
		t.Fatalf("tag must change after the poster file was replaced, still %v", replaced)
	}

	// 换过图之后依然稳定：指纹由内容决定，不是随机值。
	again := svc.itemPayload(t.Context(), &media, false, 0, false, true)["PrimaryImageTag"]
	if again != replaced {
		t.Fatalf("tag must be stable after replacement: %v != %v", again, replaced)
	}
	resetArtworkTagCache()
	recomputed := svc.itemPayload(t.Context(), &media, false, 0, false, true)["PrimaryImageTag"]
	if recomputed != replaced {
		t.Fatalf("tag must be derived from the file, cache reset changed it: %v != %v", recomputed, replaced)
	}
}

// TestArtworkTagHotPathReusesCache：缓存窗口内即使文件 mtime 变了也不重新
// stat（热路径命中缓存）；清掉缓存后才反映新 mtime。
func TestArtworkTagHotPathReusesCache(t *testing.T) {
	resetArtworkTagCache()
	svc := newTestEmbyService(t)
	lib := model.Library{Name: "电影", Path: "/media/movies", Type: "movie", Enabled: true}
	if err := svc.repo.Library.Create(t.Context(), &lib); err != nil {
		t.Fatalf("create library: %v", err)
	}
	poster := writeCoverTestImage(t, filepath.Join(t.TempDir(), "movie", "poster.jpg"), 1000, 1500)
	media := newTaggedMedia(t, svc, lib, "tag-cache-1", poster)

	first := svc.itemPayload(t.Context(), &media, false, 0, false, true)["PrimaryImageTag"]
	bumped := time.Now().Add(time.Minute)
	if err := os.Chtimes(poster, bumped, bumped); err != nil {
		t.Fatalf("chtimes: %v", err)
	}
	cached := svc.itemPayload(t.Context(), &media, false, 0, false, true)["PrimaryImageTag"]
	if cached != first {
		t.Fatalf("hot path must reuse the cached fingerprint, got %v want %v", cached, first)
	}
	resetArtworkTagCache()
	fresh := svc.itemPayload(t.Context(), &media, false, 0, false, true)["PrimaryImageTag"]
	if fresh == first {
		t.Fatalf("after the cache window the new mtime must change the tag, still %v", fresh)
	}
}

// TestArtworkTagFallsBackToIDWithoutLocalFile：远程海报 / 不存在的本地文件
// 一律退化为条目 ID（向后兼容，不报错、不发网络请求）。
func TestArtworkTagFallsBackToIDWithoutLocalFile(t *testing.T) {
	resetArtworkTagCache()
	svc := newTestEmbyService(t)
	lib := model.Library{Name: "电影", Path: "/media/movies", Type: "movie", Enabled: true}
	if err := svc.repo.Library.Create(t.Context(), &lib); err != nil {
		t.Fatalf("create library: %v", err)
	}
	remote := newTaggedMedia(t, svc, lib, "tag-remote-poster", "https://example.com/poster.jpg")
	if got := svc.itemPayload(t.Context(), &remote, false, 0, false, true)["PrimaryImageTag"]; got != remote.ID {
		t.Fatalf("remote poster tag = %v, want entry ID %q", got, remote.ID)
	}
	missing := newTaggedMedia(t, svc, lib, "tag-missing-poster", filepath.Join(t.TempDir(), "gone", "poster.jpg"))
	if got := svc.itemPayload(t.Context(), &missing, false, 0, false, true)["PrimaryImageTag"]; got != missing.ID {
		t.Fatalf("missing local poster tag = %v, want entry ID %q", got, missing.ID)
	}
}
