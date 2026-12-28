package reader

import (
	"strings"
	"testing"
)

func TestPreviewMediaIDRoundTrip(t *testing.T) {
	id := PreviewMediaID(1, "https://src.example.com", "https://src.example.com/book/1")
	bookType, origin, bookURL, ok := ParsePreviewMediaID(id)
	if !ok || bookType != 1 || origin != "https://src.example.com" || bookURL != "https://src.example.com/book/1" {
		t.Fatalf("round trip = %d %q %q %v", bookType, origin, bookURL, ok)
	}
	book, ok := PreviewBookFromMediaID(id)
	if !ok || book.Type != 1 || book.Origin != origin || book.BookURL != bookURL {
		t.Fatalf("PreviewBookFromMediaID = %+v, ok=%v", book, ok)
	}
	for _, bad := range []string{"", "book-uuid", "pv1.not-base64!!", PreviewMediaID(0, "", "https://b")} {
		if _, ok := PreviewBookFromMediaID(bad); ok {
			t.Fatalf("应拒绝非法试读标识 %q", bad)
		}
	}
}

func TestGetPreviewContentDoesNotJoinShelf(t *testing.T) {
	srv := e2eServer()
	defer srv.Close()

	svc, _ := newLoginTestService(t)
	ctx := t.Context()
	importTestSource(t, svc, e2eSourceJSON(srv.URL), srv.URL)

	out, err := svc.GetPreviewContent(ctx, "u1", PreviewContentInput{
		SourceURL:    srv.URL,
		OriginName:   "测试源",
		BookURL:      srv.URL + "/book/1",
		BookName:     "斗破苍穹",
		ChapterURL:   srv.URL + "/book/1/c1",
		ChapterTitle: "第1章",
		ChapterIndex: 0,
	}, ContentOptions{})
	if err != nil {
		t.Fatalf("GetPreviewContent 失败: %v", err)
	}
	if out.Type != "text" || !strings.Contains(out.Content, "萧炎浴火重生") {
		t.Fatalf("试读正文异常: %+v", out)
	}

	books, err := svc.ListBooks(ctx, "u1")
	if err != nil {
		t.Fatal(err)
	}
	if len(books) != 0 {
		t.Fatalf("试读后书架应仍为空，实际有 %d 本", len(books))
	}
}
