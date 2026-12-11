package service

import (
	"fmt"
	"testing"
	"time"

	"github.com/truewhile/MeBox/internal/model"
)

// 文件名里的 4 位数字必须落在合理年份区间才算年份。回归背景：频道号、分辨率
// 之类的数字（形如 @sample2048）曾被当成发行年份写进 media.year，导致出现 2048
// 这种越界值。越界候选一律丢弃，不写入。
func TestCleanQueryDropsImplausibleYear(t *testing.T) {
	current := time.Now().Year()
	cases := []struct {
		name string
		in   string
		want int
	}{
		{"频道号不当成年份", "/media/movies/示例番剧@sample2048/示例番剧@sample2048.mp4", 0},
		{"尾随频道号不当成年份", "/media/movies/示例番剧@sample2048.1080p.mkv", 0},
		{"无 4 位数字", "/media/movies/示例番剧.【超清2K增强】.SHOW-1001.mkv", 0},
		{"早于下限的数字丢弃", "/media/movies/示例番剧.1899.mkv", 0},
		// 上限是当前年 + 1，所以当前年 + 2 一定越界。这里不写固定值：
		// 固定值（如 2099）跑到临近那年就会变成合法年份，用例假失败。
		{"远期数字丢弃", fmt.Sprintf("/media/movies/示例番剧.%d.mkv", current+2), 0},
		{"正常年份保留", "/media/movies/示例番剧.SHOW-1001.2023.1080p.mkv", 2023},
		{"当前年保留", fmt.Sprintf("/media/movies/示例番剧.%d.2160p.mkv", current), current},
		{"次年定档保留", fmt.Sprintf("/media/movies/示例番剧.%d.2160p.mkv", current+1), current + 1},
		{"越界值在前不影响后面的真年份", "/media/movies/@sample2048.示例番剧.2023.mkv", 2023},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			_, got := CleanQuery(tc.in)
			if got != tc.want {
				t.Errorf("CleanQuery(%q) year = %d, want %d", tc.in, got, tc.want)
			}
		})
	}
}

// yearFromText 是同一套裸扫正则的另一个入口（刮削搜索的年份提示），同样不能
// 把越界的 4 位数字当成 hint 交出去。
func TestYearFromTextDropsImplausibleYear(t *testing.T) {
	cases := map[string]int{
		"/media/movies/示例番剧@sample2048/示例番剧@sample2048.mp4": 0,
		"/media/movies/示例番剧.SHOW-1001.2023.mkv":             2023,
	}
	for in, want := range cases {
		if got := yearFromText(in); got != want {
			t.Errorf("yearFromText(%q) = %d, want %d", in, got, want)
		}
	}
}

// NFO 与 TMDb 给出的年份是权威显式值，不受文件名的年份区间校验影响：
// 既不会被丢弃，也不会被压缩到 [1900, 当前年+1]。
func TestExplicitMetadataYearIsNotRangeChecked(t *testing.T) {
	cases := []struct {
		name string
		year int
	}{
		{"常规年份", 2010},
		// 固定 2099 是刻意的：本用例证明的是「显式年份不受上限约束」，
		// 固定值越远越有说服力，且期望值就是原值本身——即使将来 2099 变成
		// 合法年份，断言依然成立，不会假失败。
		{"远期显式年份照写", 2099},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			local := metadataFromDoc(&nfoDocument{Year: nfoInt(tc.year)}, "/media/movies", false)
			if local.Year != tc.year {
				t.Fatalf("metadataFromDoc year = %d, want %d", local.Year, tc.year)
			}
			media := &model.Media{}
			applyLocalMetadata(media, local)
			if media.Year != tc.year {
				t.Fatalf("applyLocalMetadata year = %d, want %d", media.Year, tc.year)
			}
		})
	}
}
