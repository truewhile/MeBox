// 本文件是人员字段的「中文优先」合并规则，TMDb 采集与本地（Emby / NFO）两路
// 数据写入时共用同一套口径。
//
// 背景：TMDb 请求已经带 language=zh-CN（tmdb_people.go 里两个人的端点都加了），
// 所以人名是中文（姜武）；但 TMDb 的 character（角色名）只给英文
// （Wang Yongzhang），中文角色名只存在于 Emby / NFO 灌进来的数据里。
// 采集层因此不能无脑「新值覆盖旧值」——重抓一次就会把中文角色名换成英文。
package service

import "strings"

// CJK 统一表意文字基本区的边界（\u4e00-\u9fff）。
const (
	cjkTableStart = '\u4e00'
	cjkTableEnd   = '\u9fff'
)

// hasCJK 报告 s 是否至少含一个 CJK 统一表意文字。
//
// 只认基本区：扩展 A/B 区与兼容表意文字（生僻字、日文异体字）在人名里极少，
// 为它们放宽范围会把「〇」「々」这类符号也当成中文，反而误判。
func hasCJK(s string) bool {
	for _, r := range s {
		if r >= cjkTableStart && r <= cjkTableEnd {
			return true
		}
	}
	return false
}

// preferCJK 合并同一语义的字段（人名 / 角色名）：中文永远赢过非中文。
//
// 规则：
//   - incoming 含中文 → 用 incoming（TMDb 同步过来的中文名可以刷新旧值）；
//   - current 含中文、incoming 不含 → 保留 current（英文不要覆盖中文）；
//   - 两边都不含中文 → incoming 非空就用 incoming，incoming 为空保留 current
//     （空值不能把已有内容清掉）。
func preferCJK(current, incoming string) string {
	current = strings.TrimSpace(current)
	incoming = strings.TrimSpace(incoming)
	if hasCJK(incoming) {
		return incoming
	}
	if hasCJK(current) {
		return current
	}
	if incoming != "" {
		return incoming
	}
	return current
}

// preferCJKIfEmpty 只在 current 为空时才用 incoming，用于简介这类长文本。
//
// 简介会反复采集：直接覆盖会把 Emby / NFO 里更完整的中文简介换成 TMDb 在
// zh-CN 下经常返回的空串或一句话，所以这条字段只补空、不刷新。
func preferCJKIfEmpty(current, incoming string) string {
	if strings.TrimSpace(current) != "" {
		return current
	}
	return strings.TrimSpace(incoming)
}
