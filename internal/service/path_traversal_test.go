package service

import (
	"path/filepath"
	"strings"
	"testing"
)

// 路径越界判定必须按路径段比较，不能对原始字符串或 filepath.Rel 的结果做
// 「..」前缀/子串匹配：
//   - 名字里带连续点（上游把长标题截断成「示例番剧...... 1」）是正常媒体；
//   - 首段以两个点开头的合法目录（「..先导集」）同样不是上级目录。
//
// 这张表把「真穿越必须拒」与「带点的正常路径必须放行」放在一起，任何一侧
// 回退成子串匹配都会让本用例失败。
func TestPathWithinUsesSegmentComparison(t *testing.T) {
	absRoot := filepath.Join(string(filepath.Separator)+"media", "剧集")
	cases := []struct {
		name string
		root string
		path string
		want bool
	}{
		{"上级目录穿越", absRoot, filepath.Join(absRoot, "..", "..", "etc", "passwd"), false},
		{"中段上跳越界", absRoot, filepath.Join(absRoot, "a", "..", "..", "b"), false},
		{"末段就是两个点", absRoot, filepath.Join(absRoot, ".."), false},
		{"根目录本身", absRoot, absRoot, true},
		{"普通剧集路径", absRoot, filepath.Join(absRoot, "示例番剧 (2023)", "Season 1", "示例番剧 - S01E01 - 第 1 集.strm"), true},
		{"名字含连续点", absRoot, filepath.Join(absRoot, "示例番剧...... 1", "x.strm"), true},
		{"首段以两个点开头", absRoot, filepath.Join(absRoot, "... 1", "x.strm"), true},
		{"首段以两个点加文字开头", absRoot, filepath.Join(absRoot, "..先导集", "x.strm"), true},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			if got := pathWithin(tc.path, tc.root); got != tc.want {
				t.Fatalf("pathWithin(%q, %q) = %v, want %v", tc.path, tc.root, got, tc.want)
			}
		})
	}

	// 相对根（整理源目录常见形态）同样按段判断。
	relRoot := filepath.Join("media", "downloads")
	relCases := []struct {
		name string
		path string
		want bool
	}{
		{"相对路径上跳", filepath.Join(relRoot, "a", "..", "..", "b"), false},
		{"相对路径放行", filepath.Join(relRoot, "示例番剧...... 1", "x.strm"), true},
	}
	for _, tc := range relCases {
		t.Run(tc.name, func(t *testing.T) {
			if got := pathWithin(tc.path, relRoot); got != tc.want {
				t.Fatalf("pathWithin(%q, %q) = %v, want %v", tc.path, relRoot, got, tc.want)
			}
		})
	}
}

// hasParentDirSegment 是「必须拒绝任何上级目录引用」场景（备份文件名、解压
// 条目名）的统一判据：除以分隔符拆段后逐段比较，含连续点的名字不算穿越。
func TestHasParentDirSegment(t *testing.T) {
	cases := []struct {
		name string
		path string
		want bool
	}{
		{"经典穿越", "../../etc/passwd", true},
		{"中段上跳", "a/../../b", true},
		{"反斜杠穿越", `..\..\evil`, true},
		{"只有两个点", "..", true},
		{"末尾上跳被规范化消掉", "示例番剧/..", false},
		{"普通剧集路径", "示例番剧 (2023)/Season 1/示例番剧 - S01E01 - 第 1 集.strm", false},
		{"名字含连续点", "示例番剧...... 1/x.strm", false},
		{"首段以两个点加文字开头", "..先导集/x.strm", false},
		{"点号后缀文件", "poster...jpg", false},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			if got := hasParentDirSegment(tc.path); got != tc.want {
				t.Fatalf("hasParentDirSegment(%q) = %v, want %v", tc.path, got, tc.want)
			}
		})
	}
}

// 备份文件名校验：仍要拒绝一切带分隔符或上级目录引用的名字，但不再因为名字
// 里有连续点就判成穿越。
func TestIsValidBackupFilenameKeepsDottedNames(t *testing.T) {
	cases := []struct {
		name string
		in   string
		want bool
	}{
		{"正常备份名", "mebox_20260611_010203.db", true},
		{"名字含连续点", "mebox_2026..11.db", true},
		{"上级目录", "../evil.db", false},
		{"Windows 上级目录", `..\evil.db`, false},
		{"子目录", "nested/evil.db", false},
		{"只有两个点", "..", false},
		{"空名", "", false},
		{"非备份后缀", "evil.sqlite", false},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			if got := isValidBackupFilename(tc.in); got != tc.want {
				t.Fatalf("isValidBackupFilename(%q) = %v, want %v", tc.in, got, tc.want)
			}
		})
	}
}

// 解压条目的路径防护（zip-slip）不能被削弱：带点前缀的合法目录要放行，
// 真正的上级目录仍然拒绝。
func TestSafeZipTargetKeepsDottedDirectories(t *testing.T) {
	root := t.TempDir()
	cases := []struct {
		name string
		in   string
		ok   bool
	}{
		{"正斜杠穿越", "../evil.exe", false},
		{"反斜杠穿越", `..\evil.exe`, false},
		{"绝对路径", "/tmp/evil.exe", false},
		{"中段上跳", "bin/../../evil.exe", false},
		{"正常条目", "ffmpeg/bin/ffmpeg.exe", true},
		{"首段以两个点加文字开头", "..先导集/ffmpeg.exe", true},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			got, err := safeZipTarget(root, tc.in)
			if tc.ok {
				if err != nil {
					t.Fatalf("safeZipTarget(%q) = %v, want it accepted", tc.in, err)
				}
				if !pathWithin(got, root) {
					t.Fatalf("safeZipTarget(%q) = %q, want a path inside %q", tc.in, got, root)
				}
				return
			}
			if err == nil {
				t.Fatalf("safeZipTarget(%q) allowed a zip-slip path", tc.in)
			}
		})
	}
}

// strm 同步目录的目标拼接：非法段会被清洗掉，但结果必须始终落在根目录内——
// 含连续点的合法相对路径不能被误伤成「越界」。
func TestJoinLocalRelKeepsDottedNames(t *testing.T) {
	root := t.TempDir()
	dotted := filepath.Join("示例番剧...... 1", "x.strm")
	got, err := joinLocalRel(root, dotted)
	if err != nil {
		t.Fatalf("joinLocalRel(%q) = %v, want it accepted", dotted, err)
	}
	if got != filepath.Join(root, dotted) {
		t.Fatalf("joinLocalRel(%q) = %q, want %q", dotted, got, filepath.Join(root, dotted))
	}

	// 归一化后仍指向根目录之外的情况必须报错，而不是悄悄拼到根下。
	escaped, err := joinLocalRel(root, filepath.Join("a", "..", "..", "b"))
	if err != nil {
		t.Fatalf("joinLocalRel 对可清洗的相对路径返回错误: %v", err)
	}
	if !pathWithin(escaped, root) {
		t.Fatalf("joinLocalRel 越界: %q 不在 %q 内", escaped, root)
	}
	if strings.Contains(escaped, "..") {
		t.Fatalf("joinLocalRel 结果残留上级目录段: %q", escaped)
	}
}
