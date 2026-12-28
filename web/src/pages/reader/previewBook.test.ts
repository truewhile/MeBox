import {
  buildPreviewBook,
  parsePreviewReaderSearch,
  previewContentParams,
  resolvePreviewChapterIndex,
} from './previewBook.ts'

function assert(cond: boolean, msg: string) {
  if (!cond) throw new Error(`previewBook: ${msg}`)
}

const search = new URLSearchParams({
  source_url: 'https://src.example.com',
  book_url: 'https://src.example.com/book/1',
  name: '斗破苍穹',
  author: '天蚕土豆',
  type: '2',
  chapter: '99',
  chapter_url: 'https://src.example.com/book/1/c3',
}).toString()

const q = parsePreviewReaderSearch(search)
const book = buildPreviewBook(q)
const chapters = [
  { index: 0, title: '序', url: 'https://src.example.com/v0', is_volume: true },
  { index: 1, title: '第1章', url: 'https://src.example.com/book/1/c1', is_volume: false },
  { index: 2, title: '第2章', url: 'https://src.example.com/book/1/c2', is_volume: false },
  { index: 3, title: '第3章', url: 'https://src.example.com/book/1/c3', is_volume: false },
]

assert(book.id.startsWith('preview:'), 'preview book id prefix')
assert(book.origin === q.sourceUrl && book.book_url === q.bookUrl && book.type === 2, 'preview book fields')
assert(resolvePreviewChapterIndex(chapters, q) === 3, 'chapter_url takes precedence over stale chapter param')
assert(resolvePreviewChapterIndex(chapters, { ...q, chapterUrl: '', chapterParam: '0' }) === 1, 'volume index rejected -> first readable')
assert(resolvePreviewChapterIndex(chapters, { ...q, chapterUrl: '', chapterParam: '2' }) === 2, 'numeric chapter fallback')

const params = previewContentParams(book, chapters[3], 3)
assert(params.chapter_url === chapters[3].url && params.chapter === 3 && params.source_url === q.sourceUrl, 'content params')

console.log('previewBook.test.ts ok')
