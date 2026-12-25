package service

import "strings"

// embyFieldsWant 判断客户端是否点名要某个重字段。
//
// 列表接口默认返回轻量字段（Emby 协议里 Fields 就是干这个的）。但为兼容
// 「不传 Fields、可能依赖全量返回」的老客户端，调用方应写成
// `len(p.Fields) == 0 || embyFieldsWant(p.Fields, "MediaSources")`。
func embyFieldsWant(fields []string, name string) bool {
	for _, f := range fields {
		if strings.EqualFold(strings.TrimSpace(f), name) {
			return true
		}
	}
	return false
}

// embyWantsMediaSources 是列表接口的统一判据：只有客户端在 Fields 里点名
// MediaSources 才生成。
//
// 依据 Emby 协议：列表接口的 Fields 就是用来声明「这次要哪些重字段」的，
// 不声明则不返回 MediaSources。早期为兼容老客户端做成「没传 Fields 也给」，
// 代价是每张卡都要反查同组版本行、再找外挂字幕（实测每卡约 2 ms，
// 一次翻 200 张卡就是 400 ms）。多数移动端客户端本来就会带 Fields 且不含
// MediaSources，PC 端带的是空值——从 2026-12-24 起两者都按「没点名就不给」处理。
func embyWantsMediaSources(fields []string) bool {
	return embyFieldsWant(fields, "MediaSources")
}
