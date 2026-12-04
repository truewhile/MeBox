package service

import "testing"

// TestHasCJK 覆盖人员字段判定要用的几类字符串：纯中文、中英混排、纯英文、
// 空串与标点。只认基本区表意文字，日文假名与符号不算中文。
func TestHasCJK(t *testing.T) {
	cases := []struct {
		name string
		in   string
		want bool
	}{
		{"纯中文", "姜武", true},
		{"中英混排", "姜武 Jiang Wu", true},
		{"纯英文", "Jiang Wu", false},
		{"空串", "", false},
		{"只有标点", " - ", false},
		{"日文假名", "タケシ", false},
	}
	for _, c := range cases {
		t.Run(c.name, func(t *testing.T) {
			if got := hasCJK(c.in); got != c.want {
				t.Fatalf("hasCJK(%q) = %v, want %v", c.in, got, c.want)
			}
		})
	}
}

// TestPreferCJK 覆盖四种组合：中→中（刷新）、中→英（保留中文）、英→中（用中文）、
// 空→英（用英文），外加两个空值兜底。
func TestPreferCJK(t *testing.T) {
	cases := []struct {
		name     string
		current  string
		incoming string
		want     string
	}{
		{"中→中", "王永章", "姜武", "姜武"},
		{"中→英", "王永章", "Wang Yongzhang", "王永章"},
		{"英→中", "Wang Yongzhang", "王永章", "王永章"},
		{"空→英", "", "Wang Yongzhang", "Wang Yongzhang"},
		{"英语→空", "Jiang Wu", "", "Jiang Wu"},
		{"空→空", "", "", ""},
	}
	for _, c := range cases {
		t.Run(c.name, func(t *testing.T) {
			if got := preferCJK(c.current, c.incoming); got != c.want {
				t.Fatalf("preferCJK(%q, %q) = %q, want %q", c.current, c.incoming, got, c.want)
			}
		})
	}
}

// TestPreferCJKIfEmpty 验证长文本只补空：已有简介（无论中英）一律保留。
func TestPreferCJKIfEmpty(t *testing.T) {
	if got := preferCJKIfEmpty("中文简介", "英文 biography"); got != "中文简介" {
		t.Fatalf("已有内容被覆盖: %q", got)
	}
	if got := preferCJKIfEmpty("  ", "中文简介"); got != "中文简介" {
		t.Fatalf("空字段没有补上: %q", got)
	}
	if got := preferCJKIfEmpty("", ""); got != "" {
		t.Fatalf("两空应保持空: %q", got)
	}
}
