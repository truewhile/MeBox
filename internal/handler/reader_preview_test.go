package handler

import (
	"encoding/json"
	"fmt"
	"net/http"
	"net/http/httptest"
	"net/url"
	"strings"
	"testing"

	"github.com/truewhile/MeBox/internal/service/reader"
)

func TestPreviewContentAndMediaProxyWithoutShelfBook(t *testing.T) {
	upstream := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		switch {
		case strings.HasPrefix(r.URL.Path, "/ch/"):
			w.Header().Set("Content-Type", "text/html; charset=utf-8")
			_, _ = w.Write([]byte(`<div id="content">这是一段试读正文</div>`))
		case r.URL.Path == "/pic.png":
			w.Header().Set("Content-Type", "image/png")
			_, _ = w.Write([]byte("png-bytes-for-preview"))
		default:
			http.NotFound(w, r)
		}
	}))
	defer upstream.Close()

	svc := newReaderHandlerContainer(t)
	ctx := t.Context()
	rawSource := fmt.Sprintf(`{
  "bookSourceUrl": %q,
  "bookSourceName": "试读源",
  "bookSourceType": 0,
  "ruleContent": { "content": "id.content@textNodes" }
}`, upstream.URL)
	if _, err := svc.Reader.ImportSources(ctx, "u1", rawSource); err != nil {
		t.Fatalf("导入书源失败: %v", err)
	}

	router := progressRouterForTest(svc, "u1")
	router.GET("/api/reader/media", readerMediaProxyHandler(svc))

	q := url.Values{}
	q.Set("source_url", upstream.URL)
	q.Set("book_url", upstream.URL+"/book/1")
	q.Set("book_name", "试读的书")
	q.Set("chapter_url", upstream.URL+"/ch/1")
	q.Set("chapter_title", "第1章")
	w := httptest.NewRecorder()
	req := httptest.NewRequest(http.MethodGet, "/api/reader/preview/content?"+q.Encode(), nil)
	router.ServeHTTP(w, req)
	if w.Code != http.StatusOK {
		t.Fatalf("试读正文 status=%d body=%s", w.Code, w.Body.String())
	}
	var body map[string]any
	if err := json.Unmarshal(w.Body.Bytes(), &body); err != nil {
		t.Fatal(err)
	}
	if body["type"] != "text" || !strings.Contains(body["content"].(string), "试读正文") {
		t.Fatalf("正文内容不符: %v", body)
	}

	// 书架必须仍然为空（连 GET /reader/books 也确认一次）。
	wBooks := httptest.NewRecorder()
	router.ServeHTTP(wBooks, httptest.NewRequest(http.MethodGet, "/api/reader/books", nil))
	var listResp struct {
		Books []any `json:"books"`
	}
	if err := json.Unmarshal(wBooks.Body.Bytes(), &listResp); err != nil {
		t.Fatal(err)
	}
	if len(listResp.Books) != 0 {
		t.Fatalf("试读后书架出现 %d 本书", len(listResp.Books))
	}

	// 试读签名媒体代理解析出内存书（不入库）即可带书源头拉流。
	mediaURL := svc.Reader.ProxyURL(reader.PreviewMediaID(0, upstream.URL, upstream.URL+"/book/1"), upstream.URL+"/pic.png")
	wMedia := httptest.NewRecorder()
	router.ServeHTTP(wMedia, httptest.NewRequest(http.MethodGet, mediaURL, nil))
	if wMedia.Code != http.StatusOK || wMedia.Body.String() != "png-bytes-for-preview" {
		t.Fatalf("试读媒体代理失败 status=%d body=%q", wMedia.Code, wMedia.Body.String())
	}
}
