package database

import (
	"path/filepath"
	"testing"
)

// relativePathWithinRoot 决定存量媒体能不能关联到库根目录，判定必须按路径段
// 比较：名字里带连续点（上游截断的长标题）是正常媒体，不能被当成上级目录
// 漏掉；真正的上级目录引用仍然要拒。
func TestRelativePathWithinRootUsesSegmentComparison(t *testing.T) {
	root := filepath.Join(string(filepath.Separator)+"media", "剧集")
	cases := []struct {
		name    string
		path    string
		root    string
		wantRel string
		wantOK  bool
	}{
		{
			name:    "普通剧集文件",
			path:    filepath.Join(root, "示例番剧 (2023)", "Season 1", "示例番剧 - S01E01 - 第 1 集.strm"),
			root:    root,
			wantRel: filepath.Join("示例番剧 (2023)", "Season 1", "示例番剧 - S01E01 - 第 1 集.strm"),
			wantOK:  true,
		},
		{
			name:    "名字含连续点",
			path:    filepath.Join(root, "示例番剧...... 1", "x.strm"),
			root:    root,
			wantRel: filepath.Join("示例番剧...... 1", "x.strm"),
			wantOK:  true,
		},
		{
			name:    "首段以两个点开头",
			path:    filepath.Join(root, "... 1", "x.strm"),
			root:    root,
			wantRel: filepath.Join("... 1", "x.strm"),
			wantOK:  true,
		},
		{
			name:   "上级目录穿越",
			path:   filepath.Join(root, "..", "..", "etc", "passwd"),
			root:   root,
			wantOK: false,
		},
		{
			name:   "中段上跳越界",
			path:   filepath.Join(root, "a", "..", "..", "b"),
			root:   root,
			wantOK: false,
		},
		{
			name:   "路径就是根目录",
			path:   root,
			root:   root,
			wantOK: false,
		},
		{
			name:    "cloud 前缀按段匹配",
			path:    "cloud://drive/media/示例番剧...... 1/x.strm",
			root:    "cloud://drive/media",
			wantRel: "示例番剧...... 1/x.strm",
			wantOK:  true,
		},
		{
			name:   "cloud 相邻目录不算在根内",
			path:   "cloud://drive/media2/x.strm",
			root:   "cloud://drive/media",
			wantOK: false,
		},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			rel, ok := relativePathWithinRoot(tc.path, tc.root)
			if ok != tc.wantOK {
				t.Fatalf("relativePathWithinRoot(%q, %q) ok = %v, want %v", tc.path, tc.root, ok, tc.wantOK)
			}
			if ok && rel != tc.wantRel {
				t.Fatalf("relativePathWithinRoot(%q, %q) rel = %q, want %q", tc.path, tc.root, rel, tc.wantRel)
			}
		})
	}
}
