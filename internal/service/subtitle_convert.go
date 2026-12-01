package service

import (
	"fmt"
	"regexp"
	"strings"
)

// SubtitleToWebVTT 把一条原始字幕字节转成浏览器 <track> 能解析的 WebVTT。
//
// 本地字幕由 Serve 直接读文件后转换，远程 Emby 字幕拿到的同样是原始字节，
// 走这个导出的入口做同样的转换（先归一化编码，再按 codec 转换）。
func SubtitleToWebVTT(codec string, raw []byte) (string, error) {
	text := decodeSubtitleText(raw)
	switch strings.ToLower(strings.TrimPrefix(strings.TrimSpace(codec), ".")) {
	case "vtt", "webvtt":
		return text, nil
	case "srt", "subrip":
		return srtToVTT(text), nil
	case "ass", "ssa":
		return assToVTT(text), nil
	default:
		return "", fmt.Errorf("unsupported subtitle format: %s", codec)
	}
}

// srtToVTT performs the minimal SRT -> WebVTT transformation: prepend
// "WEBVTT\n\n" and replace ',' with '.' in the timecode separators.
func srtToVTT(body string) string {
	body = strings.ReplaceAll(body, "\r\n", "\n")
	out := strings.Builder{}
	out.WriteString("WEBVTT\n\n")
	for _, line := range strings.Split(body, "\n") {
		if strings.Contains(line, "-->") {
			line = strings.ReplaceAll(line, ",", ".")
		}
		out.WriteString(line)
		out.WriteByte('\n')
	}
	return out.String()
}

// assToVTT extracts the dialogue lines from an ASS/SSA subtitle. Styling
// is dropped so the browser <track> element can still display text.
func assToVTT(body string) string {
	out := strings.Builder{}
	out.WriteString("WEBVTT\n\n")
	seen := make(map[string]struct{})
	for i, line := range strings.Split(body, "\n") {
		line = strings.TrimSpace(line)
		if !strings.HasPrefix(line, "Dialogue:") {
			continue
		}
		parts := strings.SplitN(line, ",", 10)
		if len(parts) < 10 {
			continue
		}
		start := normaliseTimecode(parts[1])
		end := normaliseTimecode(parts[2])
		text := stripASSTags(parts[9])
		if text == "" {
			continue
		}
		key := start + "\x00" + end + "\x00" + text
		if _, duplicate := seen[key]; duplicate {
			continue
		}
		seen[key] = struct{}{}
		fmt.Fprintf(&out, "%d\n%s --> %s\n%s\n\n",
			i,
			start,
			end,
			text,
		)
	}
	return out.String()
}

func normaliseTimecode(t string) string {
	t = strings.TrimSpace(t)
	parts := strings.Split(t, ":")
	if len(parts) != 3 {
		return t
	}
	hh := parts[0]
	if len(hh) == 1 {
		hh = "0" + hh
	}
	// The final segment may be "ss" or "ss.mm"/"ss.mmm"/"ss.frames". WebVTT
	// requires hh:mm:ss.mmm, so pad the millisecond part to 3 digits and cap
	// at 3. Leaving 2-digit fractions (common in ASS: "ss.cc") breaks strict
	// parsers.
	last := strings.SplitN(parts[2], ".", 2)
	sec := last[0]
	if len(sec) == 1 {
		sec = "0" + sec
	}
	frac := ""
	if len(last) == 2 {
		frac = last[1]
		// ASS centiseconds -> WebVTT milliseconds: append a trailing zero so
		// "51" becomes "510", "123" stays "123".
		if len(frac) < 3 {
			frac += strings.Repeat("0", 3-len(frac))
		} else if len(frac) > 3 {
			frac = frac[:3]
		}
	}
	out := hh + ":" + parts[1] + ":" + sec
	if frac != "" {
		out += "." + frac
	}
	return out
}

var assTag = regexp.MustCompile(`\{[^}]*\}`)

func stripASSTags(s string) string {
	s = assTag.ReplaceAllString(s, "")
	s = strings.ReplaceAll(s, `\N`, "\n")
	s = strings.ReplaceAll(s, `\n`, "\n")
	s = strings.ReplaceAll(s, `\h`, "\u00a0")
	return strings.TrimSpace(s)
}
