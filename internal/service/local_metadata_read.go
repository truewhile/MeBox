package service

import (
	"bytes"
	"encoding/xml"
	"errors"
	"os"
	"path/filepath"
	"strings"
)

// ReadLocalMetadata reads sidecar NFO files for a media path. For TV/anime it
// merges show-level tvshow.nfo with episode-level sidecar metadata.
func ReadLocalMetadata(mediaPath, libraryRoot string, seriesLike bool) (*LocalMetadata, error) {
	if seriesLike {
		return readSeriesMetadata(mediaPath, libraryRoot)
	}
	doc, path, err := findMovieNFO(mediaPath, libraryRoot)
	if err != nil {
		// 坏 NFO（非法字符、编码错误）与「没有 NFO」对扫描器应当等价：
		// 两种情况都退到纯 artwork 扫描，至少把同目录的海报捡回来。
		// 早先非 ErrNotExist 的错误直接向上抛，导致一条坏 NFO 让整条媒体
		// 连标题、简介、封面全部丢失（2026-12-23 实测 84 个目录受影响）。
		if !errors.Is(err, os.ErrNotExist) {
			if meta := metadataFromArtwork(mediaPath, "", libraryRoot); meta != nil {
				return meta, nil
			}
			return nil, nil
		}
		return metadataFromArtwork(mediaPath, "", libraryRoot), nil
	}
	meta := metadataFromDoc(doc, filepath.Dir(path), false)
	mergeArtworkMetadata(meta, mediaPath, filepath.Dir(path), libraryRoot)
	// A sidecar written while resolution tokens were misread as SxxExx must not
	// reintroduce the bogus season/episode on rescan.
	dropResolutionArtifactEpisodeIdentity(meta, mediaPath)
	return meta, nil
}

func findMovieNFO(mediaPath, libraryRoot string) (*nfoDocument, string, error) {
	mediaDir := filepath.Dir(mediaPath)
	adultCode := AdultCodeFromMediaPath(mediaPath)
	names := make([]string, 0, 8)
	for _, base := range mediaSidecarBaseVariants(mediaPath) {
		names = append(names, base+".nfo")
	}
	names = append(names, "movie.nfo", filepath.Base(mediaDir)+".nfo")
	if adultCode != "" {
		names = append([]string{adultCode + ".nfo", strings.ReplaceAll(adultCode, "-", "") + ".nfo"}, names...)
	}
	seen := map[string]struct{}{}
	for _, name := range names {
		if name == ".nfo" || name == "" {
			continue
		}
		path := filepath.Join(mediaDir, name)
		key := strings.ToLower(filepath.Clean(path))
		if _, ok := seen[key]; ok {
			continue
		}
		seen[key] = struct{}{}
		if doc, _, err := decodeNFOFile(path); err == nil && doc != nil {
			return doc, path, nil
		} else if err != nil && !errors.Is(err, os.ErrNotExist) {
			return nil, "", err
		}
	}
	if libraryRoot == "" || !samePath(mediaDir, filepath.Clean(libraryRoot)) {
		matches, _ := filepath.Glob(filepath.Join(mediaDir, "*.nfo"))
		if adultCode != "" {
			codeKey := strings.ToLower(strings.ReplaceAll(adultCode, "-", ""))
			for _, match := range matches {
				baseKey := strings.ToLower(strings.ReplaceAll(strings.TrimSuffix(filepath.Base(match), filepath.Ext(match)), "-", ""))
				if strings.Contains(baseKey, codeKey) || strings.Contains(codeKey, baseKey) {
					if doc, _, err := decodeNFOFile(match); err == nil && doc != nil {
						return doc, match, nil
					} else if err != nil && !errors.Is(err, os.ErrNotExist) {
						return nil, "", err
					}
				}
			}
		}
		if len(matches) == 1 {
			if doc, _, err := decodeNFOFile(matches[0]); err == nil && doc != nil {
				return doc, matches[0], nil
			} else if err != nil && !errors.Is(err, os.ErrNotExist) {
				return nil, "", err
			}
		}
	}
	return nil, "", os.ErrNotExist
}

func readSeriesMetadata(mediaPath, libraryRoot string) (*LocalMetadata, error) {
	var meta *LocalMetadata
	showBaseDir := ""
	if showDoc, showPath, partial, err := findShowNFO(mediaPath, libraryRoot); err == nil && showDoc != nil {
		showBaseDir = filepath.Dir(showPath)
		meta = metadataFromDoc(showDoc, showBaseDir, true)
		// A truncated show NFO still yields a usable title/poster (decodePartialNFO
		// only surfaces docs with recoverable fields). Keep HasNFO so the recovered
		// title participates in series grouping; a fully partial episode match
		// below can still demote it.
		meta.HasNFO = !partial || meta.HasNFO
	} else if err != nil && !errors.Is(err, os.ErrNotExist) {
		// A damaged show NFO must not discard the whole series: readLocalScanMetadata
		// treats this as a hard failure and leaves every episode without local
		// metadata. When the show level fails we still merge the episode NFO and
		// local artwork below instead of returning early.
		meta = nil
	}

	if episodeDoc, episodePath, episodePartial, err := readEpisodeNFO(nfoPath(mediaPath)); err == nil && episodeDoc != nil {
		episodeMeta := metadataFromDoc(episodeDoc, filepath.Dir(episodePath), true)
		if meta == nil {
			meta = &LocalMetadata{}
		}
		mergeEpisodeMetadata(meta, episodeMeta, episodeDoc)
		// Only a fully valid episode NFO can confirm the match; a truncated one
		// keeps whatever the show NFO supplied but must not force scrape_status.
		if episodePartial {
			meta.HasNFO = false
		}
	}
	if meta == nil {
		meta = metadataFromArtwork(mediaPath, showBaseDir, libraryRoot)
	} else {
		mergeArtworkMetadata(meta, mediaPath, showBaseDir, libraryRoot)
	}
	// A sidecar written while resolution tokens were misread as SxxExx must not
	// reintroduce the bogus season/episode on rescan.
	dropResolutionArtifactEpisodeIdentity(meta, mediaPath)
	return meta, nil
}

// readEpisodeNFO reads the sidecar NFO next to an episode file and reports both
// the recovered document and whether it came from a truncated/malformed file.
func readEpisodeNFO(path string) (*nfoDocument, string, bool, error) {
	body, err := os.ReadFile(path) // #nosec G304 -- path is a discovered NFO sidecar under the configured library root.
	if err != nil {
		return nil, "", false, err
	}
	doc, partial, err := decodePartialNFO(body)
	if err != nil {
		return nil, "", false, err
	}
	return doc, path, partial, nil
}

func decodePartialNFO(body []byte) (*nfoDocument, bool, error) {
	var doc nfoDocument
	err := xml.Unmarshal(body, &doc)
	if err == nil {
		return &doc, false, nil
	}
	// 刮削器常把 URL 里的 & 原样写进 <cover>/<thumb>/<poster>，
	// 而 XML 要求写成 &amp;。这类文件会让整份 NFO 解析失败，
	// 连带让这条媒体丢掉标题、简介和本地海报——清洗后重试一次即可救回。
	if sanitized := sanitizeBareAmpersands(body); !bytes.Equal(sanitized, body) {
		var retry nfoDocument
		if retryErr := xml.Unmarshal(sanitized, &retry); retryErr == nil {
			return &retry, false, nil
		}
	}
	if !isLikelyTruncatedXMLError(err) {
		// A real parse error unrelated to truncation: don't trust partial fields.
		return nil, false, err
	}
	// Unmarshal still fills the elements it closed before hitting the cut; treat
	// those as partial show metadata instead of dropping everything.
	if doc.Title == "" && doc.OriginalTitle == "" && len(doc.Thumbs) == 0 &&
		doc.Premiered == "" && doc.Plot == "" {
		return nil, false, err
	}
	return &doc, true, nil
}

// sanitizeBareAmpersands 把没写成实体的 & 转成 &amp;，其余字节原样保留。
// 只处理 & 这一个字符，不重排、不删内容，因此改动极小且可预期。
func sanitizeBareAmpersands(body []byte) []byte {
	if bytes.IndexByte(body, '&') < 0 {
		return body
	}
	out := make([]byte, 0, len(body)+32)
	for i := 0; i < len(body); i++ {
		if body[i] != '&' {
			out = append(out, body[i])
			continue
		}
		if isXMLEntityStart(body[i:]) {
			out = append(out, '&')
			continue
		}
		out = append(out, '&', 'a', 'm', 'p', ';')
	}
	return out
}

// isXMLEntityStart 判断 b（以 & 开头）后面是否已经是合法实体引用。
func isXMLEntityStart(b []byte) bool {
	for _, name := range []string{"amp;", "lt;", "gt;", "quot;", "apos;"} {
		if bytes.HasPrefix(b[1:], []byte(name)) {
			return true
		}
	}
	// 数字字符引用：&#123; 或 &#x1F;
	if len(b) > 2 && b[1] == '#' {
		limit := len(b)
		if limit > 12 {
			limit = 12
		}
		for i := 2; i < limit; i++ {
			if b[i] == ';' {
				return true
			}
			if !(b[i] >= '0' && b[i] <= '9') && !(b[i] >= 'a' && b[i] <= 'f') &&
				!(b[i] >= 'A' && b[i] <= 'F') && b[i] != 'x' && b[i] != 'X' {
				return false
			}
		}
	}
	return false
}

func isLikelyTruncatedXMLError(err error) bool {
	for _, msg := range []string{"unexpected EOF", "EOF"} {
		if strings.Contains(strings.ToLower(err.Error()), strings.ToLower(msg)) {
			return true
		}
	}
	return false
}

func findShowNFO(mediaPath, libraryRoot string) (*nfoDocument, string, bool, error) {
	dir := filepath.Dir(mediaPath)
	root := filepath.Clean(libraryRoot)
	for {
		names := []string{"tvshow.nfo", "series.nfo"}
		base := filepath.Base(dir)
		if _, ok := seasonFromDir(base); ok {
			parentBase := filepath.Base(filepath.Dir(dir))
			names = append(names, parentBase+".nfo")
		}
		names = append(names, base+".nfo")
		for _, name := range names {
			path := filepath.Join(dir, name)
			doc, partial, err := decodeNFOFile(path)
			if doc != nil {
				return doc, path, partial, nil
			}
			if err != nil && !errors.Is(err, os.ErrNotExist) {
				return nil, "", false, err
			}
		}
		if samePath(dir, root) {
			return nil, "", false, os.ErrNotExist
		}
		parent := filepath.Dir(dir)
		if parent == dir {
			return nil, "", false, os.ErrNotExist
		}
		dir = parent
	}
}

func decodeNFOFile(path string) (*nfoDocument, bool, error) {
	body, err := os.ReadFile(path) // #nosec G304 -- path is a discovered NFO sidecar under the configured library root.
	if err != nil {
		return nil, false, err
	}
	doc, partial, err := decodePartialNFO(body)
	if err != nil {
		return nil, false, err
	}
	return doc, partial, nil
}
