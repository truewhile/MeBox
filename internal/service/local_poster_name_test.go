package service

import "testing"

// TestIsRejectedPosterNameRejectsGenericNames 锁住「通用图片名必须拒」。
func TestIsRejectedPosterNameRejectsGenericNames(t *testing.T) {
	rejected := []string{
		"disc",
		"DISC", // 大小写不敏感
		"fanart",
		"poster-fanart",
		"movie.backdrop",
		"sample",
		"extrafanart",
		"extrathumb",
		"disc-poster",
		"cd1-disc",
		"（fanart）", // 全角括号
		"【sample】",
		"actor",
		"actress",
		"avatar",
		"screenshot",
		"clearlogo",
		"banner",
	}
	for _, name := range rejected {
		if !isRejectedPosterName(name) {
			t.Errorf("isRejectedPosterName(%q) = false，应判为通用图名", name)
		}
	}
}

// TestIsRejectedPosterNameKeepsRealTitles 锁住「真实片名只是恰含通用词，不能被拒」。
//
// 回归背景：旧实现用 strings.Contains 做子串匹配，拒绝词表里含 "disc" / "cast" /
// "person" / "still" / "scene"，于是 discology、castleton、personaish、
// stillwaterish、scenery plays 这类片名全部被误判成通用图名。真实库里两个含 disc
// 的番剧目录共 8 条的 <stem>-poster.png 因此选不中，poster_url 留空或退回 NFO
// 里的远程签名直链（到期即 410）。2026-12-23 实测。
func TestIsRejectedPosterNameKeepsRealTitles(t *testing.T) {
	kept := []string{
		"[Vendor] discology Zero 示例番剧 零 前編 [CODE-0064]-poster",
		"discology 示例番剧 ～第一章 序章～[无修正] [CODE-0009]-poster",
		"discourse 示例番剧 3 [中文字幕]-poster",
		"castleton (2000)-poster",
		"personaish (1966)-poster",
		"stillwaterish (2021)-poster",
		"scenery plays - S01E01",
		"personable shopper (2016)-poster",
		"示例动画 - S01E01 - 示例单集名",
		"第一序列 - S02E02 - 第 2 集-poster",
		"示例电影 (2026)-poster",
	}
	for _, name := range kept {
		if isRejectedPosterName(name) {
			t.Errorf("isRejectedPosterName(%q) = true，真实片名被误拒", name)
		}
	}
}

// TestIsRejectedPosterNameHandlesEmpty 空名不 panic、不误判。
func TestIsRejectedPosterNameHandlesEmpty(t *testing.T) {
	if isRejectedPosterName("") {
		t.Fatal(`isRejectedPosterName("") = true`)
	}
	if isRejectedPosterName("---") {
		t.Fatal(`isRejectedPosterName("---") = true，纯分隔符不应判为通用名`)
	}
}
