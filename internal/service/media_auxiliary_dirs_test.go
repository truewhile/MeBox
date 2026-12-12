package service

import (
	"fmt"
	"os"
	"path/filepath"
	"testing"

	"github.com/truewhile/MeBox/internal/model"
)

// TestIsAuxiliaryMediaFolder 覆盖附属资源目录名的写法变体：
// 大小写混写、空格 / 点 / 下划线 / 连字符分隔、中文写法都应命中同一项。
func TestIsAuxiliaryMediaFolder(t *testing.T) {
	cases := []struct {
		name string
		dir  string
		want bool
	}{
		{name: "小写空格", dir: "behind the scenes", want: true},
		{name: "首字母大写", dir: "Behind The Scenes", want: true},
		{name: "点分隔", dir: "behind.the.scenes", want: true},
		{name: "下划线大写", dir: "BEHIND_THE_SCENES", want: true},
		{name: "花絮", dir: "Extras", want: true},
		{name: "特辑", dir: "Featurettes", want: true},
		{name: "预告", dir: "trailers", want: true},
		{name: "中文花絮", dir: "花絮", want: true},
		{name: "中文幕后花絮", dir: "幕后花絮", want: true},
		{name: "中文预告", dir: "预告", want: true},
		{name: "中文预告片", dir: "预告片", want: true},
		{name: "特典不收", dir: "特典", want: false},
		{name: "幕后单用不收", dir: "幕后", want: false},
		{name: "正常剧集目录", dir: "Season 1", want: false},
		{name: "同名前缀但带序号", dir: "behind the scenes 2", want: false},
		{name: "空目录名", dir: "  ", want: false},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			if got := isAuxiliaryMediaFolder(tc.dir); got != tc.want {
				t.Fatalf("isAuxiliaryMediaFolder(%q) = %v, want %v", tc.dir, got, tc.want)
			}
		})
	}
}

// TestPathSitsInAuxiliaryFolder 锁住「根内判定」的边界：根目录自身、
// 名字以两个点开头的合法子目录、以及真正的根外路径。
//
// `..先导集` 这条是回归用例：按 ".." 字符串前缀判根外会把它误判成外部路径，
// 于是 /..先导集/behind the scenes/ 整个目录漏跳过。
func TestPathSitsInAuxiliaryFolder(t *testing.T) {
	tmp := t.TempDir()
	root := filepath.Join(tmp, "library")
	cases := []struct {
		name string
		root string
		path string
		want bool
	}{
		{name: "附属目录内的指针", root: root, path: filepath.Join(root, "behind the scenes", "SHOW-1001.strm"), want: true},
		{name: "两个点开头的合法子目录", root: root, path: filepath.Join(root, "..先导集", "behind the scenes", "SHOW-1001.strm"), want: true},
		{name: "中文附属目录", root: root, path: filepath.Join(root, "幕后花絮", "SHOW-1001.strm"), want: true},
		{name: "正常剧集目录", root: root, path: filepath.Join(root, "Season 1", "SHOW-1001.strm"), want: false},
		{name: "库根自身", root: root, path: root, want: false},
		{name: "根下直属文件", root: root, path: filepath.Join(root, "SHOW-1001.strm"), want: false},
		{name: "同前缀的兄弟目录", root: root, path: filepath.Join(tmp, "library2", "behind the scenes", "SHOW-1001.strm"), want: false},
		{name: "真正的根外路径", root: root, path: filepath.Join(tmp, "behind the scenes", "SHOW-1001.strm"), want: false},
		{name: "未配置库根", root: "", path: filepath.Join(root, "behind the scenes", "SHOW-1001.strm"), want: false},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			if got := pathSitsInAuxiliaryFolder(tc.path, tc.root); got != tc.want {
				t.Fatalf("pathSitsInAuxiliaryFolder(%q, %q) = %v, want %v", tc.path, tc.root, got, tc.want)
			}
		})
	}
}

// TestScanLibrarySkipsAuxiliaryFolders 断言扫描器不再把附属资源目录里的
// .strm 当成独立影片入库：小写空格与首字母大写两种写法都不入库，正常
// Season 目录照常入库。
func TestScanLibrarySkipsAuxiliaryFolders(t *testing.T) {
	cases := []struct {
		name         string
		dir          string
		wantIngested bool
	}{
		{name: "小写空格", dir: "behind the scenes", wantIngested: false},
		{name: "首字母大写", dir: "Behind The Scenes", wantIngested: false},
		{name: "正常剧集目录", dir: "Season 1", wantIngested: true},
	}

	sc, repos := newScannerTestEnv(t)
	root := t.TempDir()
	lib := model.Library{Name: "剧集", Path: root, Type: "tv", Enabled: true}
	if err := repos.Library.Create(t.Context(), &lib); err != nil {
		t.Fatal(err)
	}

	paths := make(map[string]string, len(cases))
	for _, tc := range cases {
		dir := filepath.Join(root, tc.dir)
		if err := os.MkdirAll(dir, 0o755); err != nil {
			t.Fatal(err)
		}
		file := filepath.Join(dir, "SHOW-1001.strm")
		if err := os.WriteFile(file, []byte("https://cdn.example.com/show-1001.mkv\n"), 0o644); err != nil {
			t.Fatal(err)
		}
		paths[tc.name] = file
	}

	res, err := sc.ScanLibrary(t.Context(), lib.ID)
	if err != nil {
		t.Fatalf("scan: %v", err)
	}
	// 只有 Season 1 里的那个指针该被收进来；附属目录的两条连遍历都不该访问。
	if res.Added != 1 || res.Visited != 1 || res.ErrorCount != 0 {
		t.Fatalf("scan result = %#v, want added=1 visited=1 errors=0", res)
	}

	for _, tc := range cases {
		var count int64
		if err := repos.DB.Model(&model.Media{}).Where("path = ?", filepath.Clean(paths[tc.name])).Count(&count).Error; err != nil {
			t.Fatal(err)
		}
		want := int64(0)
		if tc.wantIngested {
			want = 1
		}
		if count != want {
			t.Fatalf("目录 %q 入库行数 = %d, want %d", tc.dir, count, want)
		}
	}
}

// TestAuxiliaryFoldersCoverChineseNames 断言中文附属目录同样被跳过，
// 而 `特典` 不在名单里（常放正经 OVA / SP），仍要照常入库。
func TestAuxiliaryFoldersCoverChineseNames(t *testing.T) {
	cases := []struct {
		name         string
		dir          string
		wantIngested bool
	}{
		{name: "花絮", dir: "花絮", wantIngested: false},
		{name: "幕后花絮", dir: "幕后花絮", wantIngested: false},
		{name: "预告片", dir: "预告片", wantIngested: false},
		{name: "特典不跳过", dir: "特典", wantIngested: true},
	}

	sc, repos := newScannerTestEnv(t)
	root := t.TempDir()
	lib := model.Library{Name: "剧集", Path: root, Type: "tv", Enabled: true}
	if err := repos.Library.Create(t.Context(), &lib); err != nil {
		t.Fatal(err)
	}

	paths := make(map[string]string, len(cases))
	for i, tc := range cases {
		dir := filepath.Join(root, tc.dir)
		if err := os.MkdirAll(dir, 0o755); err != nil {
			t.Fatal(err)
		}
		file := filepath.Join(dir, fmt.Sprintf("SHOW-100%d.strm", i+1))
		if err := os.WriteFile(file, []byte("https://cdn.example.com/show-1001.mkv\n"), 0o644); err != nil {
			t.Fatal(err)
		}
		paths[tc.name] = file
	}

	res, err := sc.ScanLibrary(t.Context(), lib.ID)
	if err != nil {
		t.Fatalf("scan: %v", err)
	}
	if res.Added != 1 || res.Visited != 1 || res.ErrorCount != 0 {
		t.Fatalf("scan result = %#v, want added=1 visited=1 errors=0", res)
	}
	for _, tc := range cases {
		var count int64
		if err := repos.DB.Model(&model.Media{}).Where("path = ?", filepath.Clean(paths[tc.name])).Count(&count).Error; err != nil {
			t.Fatal(err)
		}
		want := int64(0)
		if tc.wantIngested {
			want = 1
		}
		if count != want {
			t.Fatalf("目录 %q 入库行数 = %d, want %d", tc.dir, count, want)
		}
	}
}

// TestScanLibraryKeepsRootNamedExtras 锁住「库根本身就叫 Extras」这个例外：
// 根目录自身不参与跳过，根下的直属视频必须入库；只有根以下的附属目录才跳过。
func TestScanLibraryKeepsRootNamedExtras(t *testing.T) {
	sc, repos := newScannerTestEnv(t)
	root := filepath.Join(t.TempDir(), "Extras")
	if err := os.MkdirAll(root, 0o755); err != nil {
		t.Fatal(err)
	}
	lib := model.Library{Name: "剧集", Path: root, Type: "tv", Enabled: true}
	if err := repos.Library.Create(t.Context(), &lib); err != nil {
		t.Fatal(err)
	}

	rootFile := filepath.Join(root, "SHOW-1001.strm")
	if err := os.WriteFile(rootFile, []byte("https://cdn.example.com/show-1001.mkv\n"), 0o644); err != nil {
		t.Fatal(err)
	}
	auxDir := filepath.Join(root, "behind the scenes")
	if err := os.MkdirAll(auxDir, 0o755); err != nil {
		t.Fatal(err)
	}
	auxFile := filepath.Join(auxDir, "SHOW-1001-fanart1.strm")
	if err := os.WriteFile(auxFile, []byte("https://cdn.example.com/fanart1.mkv\n"), 0o644); err != nil {
		t.Fatal(err)
	}

	res, err := sc.ScanLibrary(t.Context(), lib.ID)
	if err != nil {
		t.Fatalf("scan: %v", err)
	}
	if res.Added != 1 || res.Visited != 1 || res.ErrorCount != 0 {
		t.Fatalf("scan result = %#v, want added=1 visited=1 errors=0", res)
	}
	var rootCount, auxCount int64
	if err := repos.DB.Model(&model.Media{}).Where("path = ?", filepath.Clean(rootFile)).Count(&rootCount).Error; err != nil {
		t.Fatal(err)
	}
	if err := repos.DB.Model(&model.Media{}).Where("path = ?", filepath.Clean(auxFile)).Count(&auxCount).Error; err != nil {
		t.Fatal(err)
	}
	if rootCount != 1 {
		t.Fatalf("库根为 Extras 时根下直属视频入库行数 = %d, want 1", rootCount)
	}
	if auxCount != 0 {
		t.Fatalf("库根为 Extras 时根下附属目录入库行数 = %d, want 0", auxCount)
	}
}

// TestIngestPathSkipsAuxiliaryFolders 覆盖 watcher 的单文件入口：
// 事件驱动的入库不走整库遍历，同样不能把附属目录里的指针收进来。
func TestIngestPathSkipsAuxiliaryFolders(t *testing.T) {
	sc, repos := newScannerTestEnv(t)
	root := t.TempDir()
	lib := model.Library{Name: "剧集", Path: root, Type: "tv", Enabled: true}
	if err := repos.Library.Create(t.Context(), &lib); err != nil {
		t.Fatal(err)
	}

	for _, dir := range []string{"Behind The Scenes", "幕后花絮"} {
		auxDir := filepath.Join(root, dir)
		if err := os.MkdirAll(auxDir, 0o755); err != nil {
			t.Fatal(err)
		}
		auxFile := filepath.Join(auxDir, "SHOW-1001.strm")
		if err := os.WriteFile(auxFile, []byte("https://cdn.example.com/show-1001.mkv\n"), 0o644); err != nil {
			t.Fatal(err)
		}
		if added, err := sc.IngestPath(t.Context(), lib.ID, auxFile); err != nil {
			t.Fatalf("ingest: %v", err)
		} else if added {
			t.Fatalf("附属资源目录 %q 里的指针不该被入库", dir)
		}
	}
	if got := countMedia(t, repos); got != 0 {
		t.Fatalf("media count = %d, want 0", got)
	}

	// 正常剧集目录走同一个入口仍要能入库。
	seasonDir := filepath.Join(root, "Season 1")
	if err := os.MkdirAll(seasonDir, 0o755); err != nil {
		t.Fatal(err)
	}
	seasonFile := filepath.Join(seasonDir, "SHOW-1001.strm")
	if err := os.WriteFile(seasonFile, []byte("https://cdn.example.com/show-1001.mkv\n"), 0o644); err != nil {
		t.Fatal(err)
	}
	if added, err := sc.IngestPath(t.Context(), lib.ID, seasonFile); err != nil {
		t.Fatalf("ingest: %v", err)
	} else if !added {
		t.Fatal("正常剧集目录里的文件应当入库")
	}
	if got := countMedia(t, repos); got != 1 {
		t.Fatalf("media count = %d, want 1", got)
	}
}
