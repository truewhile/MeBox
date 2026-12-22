package service

import (
	"os"
	"path/filepath"
	"strings"
	"testing"

	"github.com/truewhile/MeBox/internal/model"
	"github.com/truewhile/MeBox/internal/repository"
)

func TestMediaSidecarBaseIgnoresKeepExt(t *testing.T) {
	cases := map[string]string{
		"/media/竞女01.mkv.strm":        "竞女01",
		"/media/竞女01.mp4.strm":        "竞女01",
		"/media/竞女01.strm":            "竞女01",
		"/media/竞女01.mkv":             "竞女01",
		"/lib/Show.S01E02.mkv.strm":   "Show.S01E02",
		`C:/lib/Show.S01E02.mkv.strm`: "Show.S01E02",
	}
	for in, want := range cases {
		if got := mediaSidecarBase(in); got != want {
			t.Fatalf("mediaSidecarBase(%q)=%q want %q", in, got, want)
		}
	}
}

func TestNFOPathUsesSharedStemForKeepExt(t *testing.T) {
	got := nfoPath("/strm/竞女01.mkv.strm")
	want := filepath.Join("/strm", "竞女01.nfo")
	if got != want {
		t.Fatalf("nfoPath keep_ext = %q want %q", got, want)
	}
	if nfoPath("/strm/竞女01.mp4.strm") != want {
		t.Fatalf("mkv/mp4 versions should share nfo path")
	}
}

func TestFindMovieNFOMatchesSharedStemBesideKeepExtStrm(t *testing.T) {
	dir := t.TempDir()
	media := filepath.Join(dir, "竞女01.mkv.strm")
	nfo := filepath.Join(dir, "竞女01.nfo")
	writeFileContent(t, media, "http://example/play")
	writeFileContent(t, nfo, `<movie><title>竞女01</title></movie>`)

	doc, path, err := findMovieNFO(media, dir)
	if err != nil {
		t.Fatal(err)
	}
	if path != nfo {
		t.Fatalf("path=%q want %q", path, nfo)
	}
	if doc == nil || strings.TrimSpace(doc.Title) != "竞女01" {
		t.Fatalf("unexpected nfo doc: %#v", doc)
	}
}

func TestLocalPosterCandidatesIncludeSharedStem(t *testing.T) {
	cands := localPosterCandidates("/strm/竞女01.mkv.strm")
	found := false
	for _, name := range cands {
		if name == "竞女01-poster" || name == "竞女01" {
			found = true
			break
		}
	}
	if !found {
		t.Fatalf("expected shared stem poster candidates, got %#v", cands)
	}
}

func TestSubtitleDiscoveryMatchesSharedStemBesideKeepExt(t *testing.T) {
	dir := t.TempDir()
	mediaPath := filepath.Join(dir, "竞女01.mkv.strm")
	subPath := filepath.Join(dir, "竞女01.zh.srt")
	writeFileContent(t, mediaPath, "http://example/play")
	writeFileContent(t, subPath, "1\n00:00:01,000 --> 00:00:02,000\nhi\n")

	db := newServiceTestDB(t, &model.Media{})
	repos := repository.New(db)
	media := model.Media{Title: "竞女01", Path: mediaPath}
	if err := repos.Media.Upsert(t.Context(), &media); err != nil {
		t.Fatal(err)
	}
	svc := &SubtitleService{repo: repos}
	tracks, err := svc.discoverUncached(t.Context(), media.ID)
	if err != nil {
		t.Fatal(err)
	}
	if len(tracks) != 1 {
		t.Fatalf("tracks=%d want 1 (%#v)", len(tracks), tracks)
	}
	if tracks[0].Path != subPath {
		t.Fatalf("track path=%q want %q", tracks[0].Path, subPath)
	}
}

// 真实库里存在「<片名> .strm」这种扩展名前带空格的命名，磁盘上的边车文件写的是
// 「<片名> -poster.jpg」。基名候选必须先给出保留尾部空格的写法，否则拼出来的
// 候选名比磁盘文件名少一个空格，永远匹配不上。
func TestMediaSidecarBaseVariantsKeepTrailingSpaceSidecar(t *testing.T) {
	path := `D:\lib\DAD-003-EP19_U3C3 .strm`
	want := "DAD-003-EP19_U3C3 "
	got := mediaSidecarBaseVariants(path)
	if !containsString(got, want) {
		t.Fatalf("mediaSidecarBaseVariants(%q)=%q 缺少保留尾部空格的基名 %q", path, got, want)
	}
	if got[0] != want {
		t.Fatalf("保留尾部空格的基名应排第一，实际 %q", got)
	}
	// 第二候选仍保留去空格的写法，兼容历史上没有空格的命名。
	if !containsString(got, "DAD-003-EP19_U3C3") {
		t.Fatalf("mediaSidecarBaseVariants(%q)=%q 缺少去空格基名", path, got)
	}
}

func TestMediaSidecarBaseVariantsNormalKeepExtSidecar(t *testing.T) {
	cases := []struct {
		in   string
		want string
	}{
		{"/lib/movie.mkv.strm", "movie"},
		{"/lib/movie.strm", "movie"},
		{"/lib/movie.mkv", "movie"},
		{"/lib/Show.S01E01.mp4.strm", "Show.S01E01"},
	}
	for _, c := range cases {
		got := mediaSidecarBaseVariants(c.in)
		if len(got) == 0 || got[0] != c.want {
			t.Fatalf("mediaSidecarBaseVariants(%q)=%q 首候选应为 %q", c.in, got, c.want)
		}
		if !containsString(got, c.want) {
			t.Fatalf("mediaSidecarBaseVariants(%q)=%q 必须包含 %q", c.in, got, c.want)
		}
	}
}

func TestMediaSidecarBaseVariantsEmptyDoesNotPanicSidecar(t *testing.T) {
	for _, in := range []string{"", "   ", ".", "/lib/", "/lib/movie"} {
		got := mediaSidecarBaseVariants(in)
		for _, item := range got {
			if item == "" || item == "." {
				t.Fatalf("mediaSidecarBaseVariants(%q) 产出空基名 %q", in, got)
			}
		}
	}
	if got := mediaSidecarBaseVariants("/lib/movie"); len(got) == 0 || got[0] != "movie" {
		t.Fatalf("无扩展名首候选=%q want movie", got)
	}
}

// 端到端：磁盘上是「<片名> .strm」+「<片名> -poster.jpg」时，
// 同名海报告白候选里必须出现带空格的完整名字。
func TestLocalPosterCandidatesMatchTrailingSpaceSidecarFile(t *testing.T) {
	dir := t.TempDir()
	media := filepath.Join(dir, "DAD-003-EP19_U3C3 .strm")
	poster := filepath.Join(dir, "DAD-003-EP19_U3C3 -poster.jpg")
	writeFileContent(t, media, "http://example/play")
	writeFileContent(t, poster, "img")

	cands := localPosterPrimaryCandidates(media)
	if !containsString(cands, "DAD-003-EP19_U3C3 -poster") {
		t.Fatalf("同名海报候选=%q 缺少带空格的 %q", cands, "DAD-003-EP19_U3C3 -poster")
	}

	// 真正的症状在这层：拼错一格 → 海报解析为空。
	meta := metadataFromArtwork(media, "", "")
	if meta == nil || strings.TrimSpace(meta.PosterURL) == "" {
		t.Fatalf("尾部带空格的 .strm 解析海报为空：%#v", meta)
	}
	if !samePath(meta.PosterURL, poster) {
		t.Fatalf("PosterURL=%q want %q", meta.PosterURL, poster)
	}
}

func writeFileContent(t *testing.T, path, data string) {
	t.Helper()
	if err := os.MkdirAll(filepath.Dir(path), 0o755); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(path, []byte(data), 0o644); err != nil {
		t.Fatal(err)
	}
}
