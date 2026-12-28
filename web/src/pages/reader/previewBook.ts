import type { ReaderBook, ReaderChapter } from '../../api/reader'

// 试读（未加入书架直接阅读）的纯函数：路由参数、临时书籍对象与章节定位。
// 临时 book.id 只用于前端音频引擎与组件内标识（形如 preview:...），绝不发给书架接口。

export const PREVIEW_READER_PATH = '/reader/view/preview'
export const PREVIEW_READER_STORAGE_KEY = 'mebox.reader.preview.path'

export function isPreviewBookId(id: string): boolean {
  return id.startsWith('preview:')
}

export interface PreviewReaderQuery {
  sourceId: string
  sourceUrl: string
  originName: string
  bookUrl: string
  tocUrl: string
  name: string
  author: string
  coverUrl: string
  bookType: number
  chapterUrl: string
  chapterParam: string
}

export function parsePreviewReaderSearch(search: string): PreviewReaderQuery {
  const p = new URLSearchParams(search)
  const bookUrl = p.get('book_url') ?? ''
  const typeNum = Number(p.get('type') ?? '0')
  return {
    sourceId: p.get('origin_id') ?? p.get('source_id') ?? '',
    sourceUrl: p.get('source_url') ?? '',
    originName: p.get('origin_name') ?? '',
    bookUrl,
    tocUrl: p.get('toc_url') || bookUrl,
    name: p.get('name') ?? '',
    author: p.get('author') ?? '',
    coverUrl: p.get('cover_url') ?? '',
    bookType: Number.isInteger(typeNum) && typeNum >= 0 ? typeNum : 0,
    chapterUrl: p.get('chapter_url') ?? '',
    chapterParam: p.get('chapter') ?? '',
  }
}

export function buildPreviewBook(q: PreviewReaderQuery): ReaderBook {
  return {
    id: `preview:${encodeURIComponent(`${q.sourceUrl}\n${q.bookUrl}`)}`,
    origin: q.sourceUrl,
    origin_name: q.originName,
    book_url: q.bookUrl,
    toc_url: q.tocUrl || q.bookUrl,
    name: q.name,
    author: q.author,
    kind: '',
    cover_url: q.coverUrl,
    intro: '',
    type: q.bookType,
    latest_chapter_title: '',
    latest_chapter_time: 0,
    total_chapter_num: 0,
    dur_chapter_index: 0,
    dur_chapter_pos: 0,
    dur_chapter_title: '',
    dur_chapter_time: 0,
    order: 0,
    is_local: false,
    local_external: false,
    open_credits: 0,
    close_credits: 0,
  }
}

/** 试读起始章：优先按章节 URL 精确定位（防目录序号偏移），再退 URL chapter 参数，最后首个正文章节。 */
export function resolvePreviewChapterIndex(chapters: ReaderChapter[], q: PreviewReaderQuery): number {
  if (q.chapterUrl) {
    const byUrl = chapters.findIndex((c) => !c.is_volume && c.url === q.chapterUrl)
    if (byUrl >= 0) return byUrl
  }
  const parsed = Number(q.chapterParam)
  if (q.chapterParam.trim() !== '' && Number.isInteger(parsed) && parsed >= 0 && parsed < chapters.length && !chapters[parsed]?.is_volume) {
    return parsed
  }
  const first = chapters.findIndex((c) => !c.is_volume)
  return first >= 0 ? first : 0
}

export function previewContentParams(book: ReaderBook, ch: ReaderChapter, chapterIndex: number) {
  return {
    source_url: book.origin,
    book_url: book.book_url,
    toc_url: book.toc_url || book.book_url,
    book_name: book.name,
    book_type: book.type,
    chapter_url: ch.url,
    chapter_title: ch.title,
    chapter: chapterIndex,
  }
}

export function previewReturnPath(): string {
  try {
    return sessionStorage.getItem(PREVIEW_READER_STORAGE_KEY) || PREVIEW_READER_PATH
  } catch {
    return PREVIEW_READER_PATH
  }
}
