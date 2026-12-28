package reader

import (
	"context"
	"encoding/base64"
	"fmt"
	"strconv"
	"strings"

	"github.com/truewhile/MeBox/internal/model"
)

// 试读（未加入书架直接阅读）只复用「书源 + 书本地址」维度的正文缓存与书源会话，
// 不在 reader_books / reader_chapters / 进度表里落任何书架数据。
//
// 试读正文的签名媒体代理地址使用 PreviewMediaID 作为 b 参数：
// 它本身是公开编码的书源地址 + 书本地址 + 内容类型，安全边界由 ProxyURL 的
// HMAC 签名保证（媒体代理先验签、再解析该标识还原防盗链头所需的 origin）。

const previewMediaTokenPrefix = "pv1."

// PreviewMediaID 生成试读媒体代理用的签名主体 ID。
func PreviewMediaID(bookType int, origin, bookURL string) string {
	raw := strconv.Itoa(bookType) + "\n" + origin + "\n" + bookURL
	return previewMediaTokenPrefix + base64.RawURLEncoding.EncodeToString([]byte(raw))
}

// ParsePreviewMediaID 还原试读签名主体；非试读标识返回 ok=false。
func ParsePreviewMediaID(id string) (bookType int, origin, bookURL string, ok bool) {
	if !strings.HasPrefix(id, previewMediaTokenPrefix) {
		return 0, "", "", false
	}
	raw, err := base64.RawURLEncoding.DecodeString(strings.TrimPrefix(id, previewMediaTokenPrefix))
	if err != nil {
		return 0, "", "", false
	}
	parts := strings.SplitN(string(raw), "\n", 3)
	if len(parts) != 3 {
		return 0, "", "", false
	}
	bookType, err = strconv.Atoi(parts[0])
	if err != nil || parts[1] == "" || parts[2] == "" {
		return 0, "", "", false
	}
	return bookType, parts[1], parts[2], true
}

// PreviewBookFromMediaID 按媒体代理签名主体还原内存书籍（仅书源请求头/解密所需字段）。
func PreviewBookFromMediaID(id string) (*model.ReaderBook, bool) {
	bookType, origin, bookURL, ok := ParsePreviewMediaID(id)
	if !ok {
		return nil, false
	}
	book := &model.ReaderBook{Origin: origin, BookURL: bookURL, Type: bookType}
	book.ID = id
	return book, true
}

// PreviewContentInput 试读单章入参：全部来自详情页/目录已拿到的书源地址信息。
type PreviewContentInput struct {
	SourceURL    string
	OriginName   string
	BookURL      string
	TocURL       string
	BookName     string
	ChapterURL   string
	ChapterTitle string
	BookType     int
	ChapterIndex int
}

// GetPreviewContent 抓取未入架书籍的一章正文，走与书架正文一致的缓存、单飞、
// 用户净化规则、图片标记转换与媒体地址签名，但不写书架、目录或阅读进度。
func (s *ReaderService) GetPreviewContent(ctx context.Context, userID string, in PreviewContentInput, opts ContentOptions) (*ChapterContent, error) {
	origin := strings.TrimSpace(in.SourceURL)
	bookURL := strings.TrimSpace(in.BookURL)
	chapterURL := strings.TrimSpace(in.ChapterURL)
	if origin == "" || bookURL == "" || chapterURL == "" {
		return nil, fmt.Errorf("缺少书源或章节地址")
	}
	book := &model.ReaderBook{
		UserID:     userID,
		Origin:     origin,
		OriginName: in.OriginName,
		BookURL:    bookURL,
		TocURL:     strings.TrimSpace(in.TocURL),
		Name:       in.BookName,
		Type:       in.BookType,
	}
	book.ID = PreviewMediaID(book.Type, origin, bookURL)
	ch := model.ReaderChapter{
		BookID:   book.ID,
		Index:    in.ChapterIndex,
		Title:    in.ChapterTitle,
		URL:      chapterURL,
		IsVolume: false,
	}
	out, err := s.fetchChapterContentShared(ctx, book, ch)
	if err != nil {
		return nil, err
	}
	if out.declaredType >= 0 {
		book.Type = out.declaredType
	} else if code, ok := contentTypeCode(out.Type); ok {
		book.Type = code
	}
	if out.Type == "text" {
		out.Content = s.applyUserReplaceRules(ctx, userID, book.Name, out.Content)
	}
	direct := s.mediaDirectFor(ctx, book.Origin, opts)
	if out.Type == "text" && strings.Contains(out.Content, "<img") {
		out.Content = rewriteContentImageMarkers(out.Content, ch.URL, func(u string) string {
			if direct {
				return u
			}
			return s.ProxyURL(book.ID, u)
		})
	}
	if out.Type == "text" {
		if imgs, ok := imageMarkersOnly(out.Content); ok {
			out.Type = "image"
			out.Images = imgs
			out.Content = ""
		}
	}
	// 最终渲染类型写进签名主体，媒体代理解析出准确的 book.Type（用于无后缀音轨判断）。
	if code, ok := contentTypeCode(out.Type); ok {
		book.Type = code
	}
	book.ID = PreviewMediaID(book.Type, origin, bookURL)
	s.applyMediaURLs(ctx, book, out, direct)
	return out, nil
}
