package service

import (
	"fmt"
	"os"
	"path/filepath"
	"testing"
)

// writeMediaStub 写一个占位媒体文件。artwork 判定只看文件名与目录结构，
// 内容无所谓，所以这里写一个假的 .strm 播放地址。
func writeMediaStub(t *testing.T, path string) {
	t.Helper()
	if err := os.MkdirAll(filepath.Dir(path), 0o755); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(path, []byte("http://example/play"), 0o644); err != nil {
		t.Fatal(err)
	}
}

// 同一部片的多个版本（1080p / 2160p）只算一部作品：
// 目录里的 poster.jpg 应该被采用，而不是退到横版 thumb.jpg。
// 真实案例：电影\完美世界剧场版 九劫焚天 (2026)\ 里两个 .strm + poster.jpg(770x1080)。
func TestFirstLocalPosterAllowsGenericPosterForMultiVersionSameTitle(t *testing.T) {
	dir := t.TempDir()
	target := filepath.Join(dir, "完美世界剧场版 九劫焚天 (2026) 1080p.strm")
	writeMediaStub(t, target)
	writeMediaStub(t, filepath.Join(dir, "完美世界剧场版 九劫焚天 (2026) 2160p.strm"))
	poster := filepath.Join(dir, "poster.jpg")
	writePosterJPEG(t, poster, 770, 1080)
	writePosterJPEG(t, filepath.Join(dir, "thumb.jpg"), 2911, 1636)

	if got := firstLocalPoster(target, ""); got != poster {
		t.Fatalf("1080p/2160p 是同一部作品，应取 poster.jpg，实际 %q", got)
	}
}

// CD1/CD2 分盘是同一部作品：目录级 poster.jpg 应该被采用。
func TestFirstLocalPosterAllowsGenericPosterForDiscSplitFiles(t *testing.T) {
	dir := t.TempDir()
	target := filepath.Join(dir, "教父.cd1.strm")
	writeMediaStub(t, target)
	writeMediaStub(t, filepath.Join(dir, "教父.cd2.strm"))
	poster := filepath.Join(dir, "poster.jpg")
	writePosterJPEG(t, poster, 680, 1000)

	if got := firstLocalPoster(target, ""); got != poster {
		t.Fatalf("cd1/cd2 是同一部作品，应取 poster.jpg，实际 %q", got)
	}
}

// 分集目录（同一部剧 32 集）不放行目录级 poster.jpg：
// 这一档海报是"整部作品"的，分集应退回到同名剧照/自身海报。
func TestFirstLocalPosterRejectsGenericPosterInSeasonDir(t *testing.T) {
	root := t.TempDir()
	season := filepath.Join(root, "某剧 (2024)", "Season 01")
	for i := 1; i <= 32; i++ {
		writeMediaStub(t, filepath.Join(season, fmt.Sprintf("某剧 - S01E%02d.strm", i)))
	}
	writePosterJPEG(t, filepath.Join(season, "poster.jpg"), 1000, 1500)

	episode := filepath.Join(season, "某剧 - S01E01.strm")
	if got := firstLocalPoster(episode, ""); got != "" {
		t.Fatalf("分集条目不应把目录级 poster.jpg 当分集海报，实际 %q", got)
	}
}

// 平铺目录里 100 部不同作品共用一个裸 poster.jpg：一律不用。
func TestFirstLocalPosterRejectsGenericPosterForManyWorksFlatDir(t *testing.T) {
	dir := t.TempDir()
	for i := 1; i <= 100; i++ {
		writeMediaStub(t, filepath.Join(dir, fmt.Sprintf("平铺作品%03d 1080p.strm", i)))
	}
	writePosterJPEG(t, filepath.Join(dir, "poster.jpg"), 1000, 1500)

	target := filepath.Join(dir, "平铺作品001 1080p.strm")
	if got := firstLocalPoster(target, ""); got != "" {
		t.Fatalf("平铺目录不应共用 poster.jpg，实际 %q", got)
	}
}

// 平铺目录里名字对得上某条作品的 <片名>-poster.jpg 仍然首选。
func TestFirstLocalPosterUsesNamedPosterInFlatDir(t *testing.T) {
	dir := t.TempDir()
	for _, name := range []string{"平铺甲.strm", "平铺乙.strm", "平铺丙.strm"} {
		writeMediaStub(t, filepath.Join(dir, name))
	}
	named := filepath.Join(dir, "平铺乙-poster.jpg")
	writePosterJPEG(t, named, 1000, 1500)
	writePosterJPEG(t, filepath.Join(dir, "poster.jpg"), 1000, 1500)

	if got := firstLocalPoster(filepath.Join(dir, "平铺乙.strm"), ""); got != named {
		t.Fatalf("应取自己的 平铺乙-poster.jpg，实际 %q", got)
	}
}

// 片名只差结尾数字（娜娜14 / 娜娜141）必须算两部作品：
// 目录级 poster.jpg 不能分给它们中的任何一条。
func TestFirstLocalPosterRejectsGenericPosterWhenTitlesDifferByDigits(t *testing.T) {
	dir := t.TempDir()
	target := filepath.Join(dir, "娜娜14.strm")
	writeMediaStub(t, target)
	writeMediaStub(t, filepath.Join(dir, "娜娜141.strm"))
	writePosterJPEG(t, filepath.Join(dir, "poster.jpg"), 1000, 1500)

	if got := firstLocalPoster(target, ""); got != "" {
		t.Fatalf("娜娜14 与 娜娜141 是两部作品，不应共用 poster.jpg，实际 %q", got)
	}
}

// 裸 thumb.jpg 不知道属于哪部片：不作为海报（宁可留空）。
func TestFirstLocalPosterIgnoresBareThumbImage(t *testing.T) {
	dir := t.TempDir()
	target := filepath.Join(dir, "某电影.strm")
	writeMediaStub(t, target)
	writePosterJPEG(t, filepath.Join(dir, "thumb.jpg"), 1000, 1500)

	if got := firstLocalPoster(target, ""); got != "" {
		t.Fatalf("裸 thumb.jpg 不应作为海报，实际 %q", got)
	}
}

// 裸 cover.jpg 同样不用（cover 是音乐库专用，实测全库 0 使用）。
func TestFirstLocalPosterIgnoresBareCoverImage(t *testing.T) {
	dir := t.TempDir()
	target := filepath.Join(dir, "某电影.strm")
	writeMediaStub(t, target)
	writePosterJPEG(t, filepath.Join(dir, "cover.jpg"), 680, 1000)

	if got := firstLocalPoster(target, ""); got != "" {
		t.Fatalf("裸 cover.jpg 不应作为海报，实际 %q", got)
	}
}

// 名字对得上的 <片名>-thumb.jpg 是有识别性的兜底图，横竖都接受。
func TestFirstLocalPosterUsesNamedThumbAsFallback(t *testing.T) {
	dir := t.TempDir()
	target := filepath.Join(dir, "某电影.strm")
	writeMediaStub(t, target)
	named := filepath.Join(dir, "某电影-thumb.jpg")
	writePosterJPEG(t, named, 1920, 1080)

	if got := firstLocalPoster(target, ""); got != named {
		t.Fatalf("应取 某电影-thumb.jpg，实际 %q", got)
	}
}

// 目录级海报必须是竖版：横图（2911x1636 这类截图/剧照）不能当海报。
func TestFirstLocalPosterRejectsLandscapeGenericPoster(t *testing.T) {
	dir := t.TempDir()
	target := filepath.Join(dir, "某电影.strm")
	writeMediaStub(t, target)
	writePosterJPEG(t, filepath.Join(dir, "poster.jpg"), 2911, 1636)

	if got := firstLocalPoster(target, ""); got != "" {
		t.Fatalf("横版 poster.jpg 不应作为海报，实际 %q", got)
	}
}

// folder.jpg 是目录级竖版海报的合法名字（音乐库与部分电影目录都用它）。
func TestFirstLocalPosterAllowsFolderPoster(t *testing.T) {
	dir := t.TempDir()
	target := filepath.Join(dir, "某电影.strm")
	writeMediaStub(t, target)
	folder := filepath.Join(dir, "folder.jpg")
	writePosterJPEG(t, folder, 1000, 1500)

	if got := firstLocalPoster(target, ""); got != folder {
		t.Fatalf("应取 folder.jpg，实际 %q", got)
	}
}

// countMediaWorksInDir 数的是「作品」，不是文件个数。
func TestCountMediaWorksInDir(t *testing.T) {
	cases := []struct {
		name  string
		files []string
		want  int
	}{
		{
			name:  "同一部片两个分辨率",
			files: []string{"完美世界剧场版 九劫焚天 (2026) 1080p.strm", "完美世界剧场版 九劫焚天 (2026) 2160p.strm"},
			want:  1,
		},
		{
			name:  "CD 分盘",
			files: []string{"教父.cd1.strm", "教父.cd2.strm"},
			want:  1,
		},
		{
			name:  "同剧不同集",
			files: []string{"某剧 - S01E01.strm", "某剧 - S01E02.strm", "某剧 - S02E11.strm"},
			want:  1,
		},
		{
			name:  "片名只差结尾数字",
			files: []string{"娜娜14.strm", "娜娜141.strm"},
			want:  2,
		},
		{
			name:  "片名+序号",
			files: []string{"复仇者联盟.strm", "复仇者联盟2.strm"},
			want:  2,
		},
		{
			name:  "三部不同作品",
			files: []string{"甲.strm", "乙.strm", "丙.strm"},
			want:  2, // 找到第二部就提前返回
		},
		{
			name:  "空目录",
			files: nil,
			want:  0,
		},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			dir := t.TempDir()
			for _, name := range tc.files {
				writeMediaStub(t, filepath.Join(dir, name))
			}
			if got := countMediaWorksInDir(dir); got != tc.want {
				t.Fatalf("作品数 = %d，应为 %d", got, tc.want)
			}
		})
	}
}

// workIdentityKey 的归一化覆盖：版本/分盘/集号/季号/字幕组/语言标记都要剥掉，
// 片名（含片名里的数字）必须保留。
func TestWorkIdentityKey(t *testing.T) {
	sameGroup := [][]string{
		{
			"完美世界剧场版 九劫焚天 (2026) 1080p",
			"完美世界剧场版 九劫焚天 (2026) 2160p",
			"完美世界剧场版 九劫焚天 2026 4K UHD HDR",
		},
		{"教父.cd1", "教父.cd2", "教父.part2"},
		{"某剧 S01E01 1080p WEB-DL x264", "某剧 S02E05", "某剧.EP12.720p.HDTV"},
		{"[UHA-WINGS] 某番 第03话 [BDRIP][1080p]", "某番.第04话", "某番 第5集"},
		{"Show Season 1 1080p", "Show Season 2", "Show S03"},
		{"Movie (2020) 简繁中字", "Movie 2020 CHS", "Movie.2020.GB"},
		{"片名-01-hevc-aac", "片名 01 dts"},
	}
	for _, group := range sameGroup {
		first := workIdentityKey(group[0])
		if first == "" {
			t.Fatalf("%q 归一化后为空", group[0])
		}
		for _, other := range group[1:] {
			if got := workIdentityKey(other); got != first {
				t.Fatalf("%q → %q，应与 %q → %q 相同", other, got, group[0], first)
			}
		}
	}

	different := [][2]string{
		{"娜娜14", "娜娜141"},
		{"复仇者联盟", "复仇者联盟2"},
		{"白蛇", "白蛇3"},
		{"甲作品", "乙作品"},
	}
	for _, pair := range different {
		a, b := workIdentityKey(pair[0]), workIdentityKey(pair[1])
		if sameMediaWork(a, b) {
			t.Fatalf("%q 与 %q 判成了同一部作品（键 %q / %q）", pair[0], pair[1], a, b)
		}
	}

	// 片名里的数字不能被当噪声删掉。
	if got := workIdentityKey("白蛇3 1080p"); got != "白蛇3" {
		t.Fatalf("白蛇3 1080p → %q，应保留片名数字（白蛇3）", got)
	}
}

// 远程 NFO 海报 + 目录里只有竖版 poster.jpg：远程是死链（实测里番库 1174 条
// hembed 410 Gone），应改用本地图。这里刻意用一个「作品身份判成 2 部」的目录，
// 复现里番库 482 条救不回的形状：字幕组后缀让 workIdentityKey 无法合并，
// firstLocalPoster 的规则 2 被挡住，只能靠不依赖作品身份的兜底。
func TestRemoteNfoPosterReplacedByLocalDirPoster(t *testing.T) {
	dir := t.TempDir()
	media := filepath.Join(dir, "Implicity II［東山翔］.strm")
	writeMediaStub(t, media)
	writeMediaStub(t, filepath.Join(dir, "Implicity II［東山翔］-720p.strm"))
	writeMediaStub(t, filepath.Join(dir, "Implicity II［東山翔］-桜都字幕组-Queen Bee.strm"))
	writeFileContent(t, filepath.Join(dir, "Implicity II［東山翔］.nfo"),
		`<?xml version="1.0" encoding="utf-8"?><movie><title>Implicity II</title><thumb>https://vdownload.hembed.com/dead.jpg</thumb></movie>`)
	poster := filepath.Join(dir, "poster.jpg")
	writePosterJPEG(t, poster, 770, 1080)

	local, err := ReadLocalMetadata(media, dir, false)
	if err != nil {
		t.Fatal(err)
	}
	if local == nil {
		t.Fatal("local metadata 为空")
	}
	if local.PosterURL != poster {
		t.Fatalf("PosterURL = %q，远程死图应改用本地 %q", local.PosterURL, poster)
	}
}

// 远程 NFO 海报 + 目录里有名字对得上的 <stem>-poster.jpg：
// 要用那张（横竖都收），且优先于目录级 poster.jpg。
func TestRemoteNfoPosterReplacedByNamedLocalPoster(t *testing.T) {
	dir := t.TempDir()
	media := filepath.Join(dir, "甲片.strm")
	writeMediaStub(t, media)
	writeMediaStub(t, filepath.Join(dir, "乙片.strm"))
	writeFileContent(t, filepath.Join(dir, "甲片.nfo"),
		`<?xml version="1.0" encoding="utf-8"?><movie><title>甲片</title><thumb>https://vdownload.hembed.com/dead.jpg</thumb></movie>`)
	named := filepath.Join(dir, "甲片-poster.jpg")
	writePosterJPEG(t, named, 1920, 1080) // 横版也收：名字明确指向这条媒体
	writePosterJPEG(t, filepath.Join(dir, "poster.jpg"), 1000, 1500)

	local, err := ReadLocalMetadata(media, dir, false)
	if err != nil {
		t.Fatal(err)
	}
	if local == nil {
		t.Fatal("local metadata 为空")
	}
	if local.PosterURL != named {
		t.Fatalf("PosterURL = %q，应为同名海报 %q", local.PosterURL, named)
	}
}

// 远程 NFO 海报 + 本地只有横版图：保持远程，不主动清空。
// （名字对得上的横版图由 firstLocalPoster 既有规则接管，不属于这条兜底的范围。）
func TestRemoteNfoPosterKeptWhenLocalImagesAreLandscape(t *testing.T) {
	const remote = "https://vdownload.hembed.com/dead.jpg"
	dir := t.TempDir()
	media := filepath.Join(dir, "甲片.strm")
	writeMediaStub(t, media)
	writeMediaStub(t, filepath.Join(dir, "乙片.strm"))
	writeFileContent(t, filepath.Join(dir, "甲片.nfo"),
		`<?xml version="1.0" encoding="utf-8"?><movie><title>甲片</title><thumb>`+remote+`</thumb></movie>`)
	writePosterJPEG(t, filepath.Join(dir, "poster.jpg"), 2911, 1636)
	writePosterJPEG(t, filepath.Join(dir, "thumb.jpg"), 2911, 1636)

	local, err := ReadLocalMetadata(media, dir, false)
	if err != nil {
		t.Fatal(err)
	}
	if local == nil {
		t.Fatal("local metadata 为空")
	}
	if local.PosterURL != remote {
		t.Fatalf("PosterURL = %q，本地没有竖版图时应保持远程 %q", local.PosterURL, remote)
	}
}

// NFO 给的是本地海报：行为不变，不被新兜底改写。
func TestLocalNfoPosterUnaffectedByRemoteFallback(t *testing.T) {
	dir := t.TempDir()
	media := filepath.Join(dir, "甲片.strm")
	writeMediaStub(t, media)
	writeMediaStub(t, filepath.Join(dir, "乙片.strm"))
	writePosterJPEG(t, filepath.Join(dir, "自定海报.jpg"), 1920, 1080)
	writeFileContent(t, filepath.Join(dir, "甲片.nfo"),
		`<?xml version="1.0" encoding="utf-8"?><movie><title>甲片</title><thumb>自定海报.jpg</thumb></movie>`)
	// 目录里另有一张竖版 poster.jpg：本地海报指向既定文件，不能被兜底改成它。
	writePosterJPEG(t, filepath.Join(dir, "poster.jpg"), 1000, 1500)
	localPoster := filepath.Join(dir, "自定海报.jpg")

	local, err := ReadLocalMetadata(media, dir, false)
	if err != nil {
		t.Fatal(err)
	}
	if local == nil {
		t.Fatal("local metadata 为空")
	}
	if local.PosterURL != localPoster {
		t.Fatalf("PosterURL = %q，本地海报不应被改写（应保持 %q）", local.PosterURL, localPoster)
	}
}

// 分集条目：远程 NFO 海报 + 目录里有多集、还有一张整剧 poster.jpg。
// 多集的媒体目录这一档不参与兜底，避免一季每集都退化成同一张整剧海报。
func TestRemoteNfoPosterNotFlattenedToSeasonDirPoster(t *testing.T) {
	const remote = "https://vdownload.hembed.com/dead.jpg"
	root := t.TempDir()
	seasonDir := filepath.Join(root, "某剧 (2024)", "Season 01")
	media := filepath.Join(seasonDir, "某剧 - S01E07.strm")
	writeMediaStub(t, media)
	writeMediaStub(t, filepath.Join(seasonDir, "某剧 - S01E08.strm"))
	writeFileContent(t, filepath.Join(seasonDir, "某剧 - S01E07.nfo"),
		`<?xml version="1.0" encoding="utf-8"?><episodedetails><title>第七集</title><thumb>`+remote+`</thumb></episodedetails>`)
	writePosterJPEG(t, filepath.Join(seasonDir, "poster.jpg"), 1000, 1500)

	local, err := ReadLocalMetadata(media, root, true)
	if err != nil {
		t.Fatal(err)
	}
	if local == nil {
		t.Fatal("local metadata 为空")
	}
	if local.PosterURL != remote {
		t.Fatalf("PosterURL = %q，分集条目不应退化成本季的整剧海报（应保持 %q）", local.PosterURL, remote)
	}
}

// 回归 1：分集条目，但目录里只装了这一个视频文件（里番常见：一部作品一个
// 文件夹装一集）。不存在撞图，目录级 poster.jpg 应该用上。
func TestFirstLocalPosterAllowsGenericPosterForSingleVideoEpisodeDir(t *testing.T) {
	dir := t.TempDir()
	media := filepath.Join(dir, "人妻角色扮演咖啡廳 2 第1話.strm")
	writeMediaStub(t, media)
	poster := filepath.Join(dir, "poster.jpg")
	writePosterJPEG(t, poster, 770, 1080)

	if got := firstLocalPoster(media, ""); got != poster {
		t.Fatalf("单文件的剧集目录应取 poster.jpg，实际 %q", got)
	}
}

// 同一形状下远程 NFO 海报也要改用本地（与回归 1 配套）。
func TestRemoteNfoPosterReplacedInSingleVideoEpisodeDir(t *testing.T) {
	const remote = "https://vdownload.hembed.com/dead.jpg"
	dir := t.TempDir()
	media := filepath.Join(dir, "自宅警備員 (2019) 第1話.strm")
	writeMediaStub(t, media)
	writeFileContent(t, filepath.Join(dir, "自宅警備員 (2019) 第1話.nfo"),
		`<?xml version="1.0" encoding="utf-8"?><episodedetails><title>第1話</title><thumb>`+remote+`</thumb></episodedetails>`)
	poster := filepath.Join(dir, "poster.jpg")
	writePosterJPEG(t, poster, 770, 1080)

	local, err := ReadLocalMetadata(media, "", true)
	if err != nil {
		t.Fatal(err)
	}
	if local == nil {
		t.Fatal("local metadata 为空")
	}
	if local.PosterURL != poster {
		t.Fatalf("PosterURL = %q，单文件剧集目录应改用本地 %q", local.PosterURL, poster)
	}
}

// 回归 2：目录级 poster.jpg 是方图（音乐库 folder.jpg 200x200）。
// 方图不是横图，应当接受，不能退到单曲自己的图。
func TestFirstLocalPosterAllowsSquareGenericPoster(t *testing.T) {
	dir := t.TempDir()
	track := filepath.Join(dir, "5mg - Adieu.flac")
	if err := os.WriteFile(track, []byte("audio"), 0o644); err != nil {
		t.Fatal(err)
	}
	folder := filepath.Join(dir, "folder.jpg")
	writePosterJPEG(t, folder, 200, 200)
	writePosterJPEG(t, filepath.Join(dir, "5mg - Adieu.jpg"), 640, 640)

	if got := firstLocalPoster(track, ""); got != folder {
		t.Fatalf("方图 folder.jpg 应被接受，实际 %q", got)
	}
}

// 目录级海报是正横图（1920x1080）时仍然不用。
func TestFirstLocalPosterRejectsWideGenericPoster(t *testing.T) {
	dir := t.TempDir()
	media := filepath.Join(dir, "某电影.strm")
	writeMediaStub(t, media)
	writePosterJPEG(t, filepath.Join(dir, "poster.jpg"), 1920, 1080)

	if got := firstLocalPoster(media, ""); got != "" {
		t.Fatalf("1920x1080 横图不应作为目录级海报，实际 %q", got)
	}
}
