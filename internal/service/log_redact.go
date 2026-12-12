package service

import "github.com/truewhile/MeBox/internal/logredact"

// 本文件只剩薄委托：真正的脱敏实现集中在 internal/logredact。
//
// 保留这三个函数名是为了不动已有的 40 余处调用点（danmaku / emby_remote /
// image_proxy / scraper_artwork / ffmpeg_auto_install），同时保证「日志出口」
// 与「错误返回值」用的是同一套键名表与占位符，不会两处漂移。
//
// 新增代码不要再逐点调用这三个函数：日志走 cmd/server 的统一出口（logredact.Option），
// 只有在错误文本要进 HTTP 响应、或需要提前返回给上层时再用 redactSensitiveError。

// redactSensitiveURL 等价于 logredact.RedactSecrets：URL 只是含敏感键文本的一种形态。
func redactSensitiveURL(raw string) string {
	return logredact.RedactSecrets(raw)
}

// redactSensitiveText 等价于 logredact.RedactSecrets。
func redactSensitiveText(value string) string {
	return logredact.RedactSecrets(value)
}

// redactSensitiveError 包装错误文本，保留 errors.Is / errors.As。
func redactSensitiveError(err error) error {
	return logredact.RedactError(err)
}
