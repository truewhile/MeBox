import { api, BATCH_REQUEST_TIMEOUT, LONG_REQUEST_TIMEOUT } from './client'
import type { Library, LibraryRoot, Media, PlaybackInfo, ScanResult } from '../types'
import type { SeriesCard } from '../utils/groupSeries'
import {
  EMPTY_LIBRARY_FILTERS,
  toFilterQuery,
  type LibraryFilterParams,
} from '../utils/libraryFilters'

/** 媒体库筛选面板的可选项。 */
export interface LibraryFacets {
  genres: Array<{ name: string; count: number }>
  year_min: number
  year_max: number
}

export interface MediaPage {
  items: Media[]
  total: number
  page: number
  page_size: number
}

export interface MediaSearchPage {
  items: Media[]
  total?: number
  page?: number
  page_size?: number
}

export interface SeriesPage {
  items: SeriesCard[]
  total: number
  page: number
  page_size: number
}

export interface LibraryRootInput {
  name?: string
  path: string
  enabled?: boolean
  sort_order?: number
}

/** 详情页剧照墙的一项：服务端算好的同源地址，index 与列表顺序一致。 */
export interface MediaPhoto {
  name: string
  url: string
  /** 文件大小 + mtime 指纹；剧照替换后用它失效浏览器缓存。 */
  version?: string
}

export interface ManualScrapeCandidate {
  source: string
  media_type?: string
  title: string
  original_name?: string
  overview?: string
  poster_url?: string
  backdrop_url?: string
  year?: number
  release_date?: string
  rating?: number
  tmdb_id?: number
  bangumi_id?: number
  douban_id?: string
  thetvdb_id?: string
  languages?: string[]
  countries?: string[]
  genres?: string[]
  nsfw?: boolean
}

export interface ScrapeOptions {
  episode_artwork?: boolean
  episode_images?: boolean
  refresh_matched?: boolean
  include_matched?: boolean
}

export type ManualScrapeApplyOptions = ScrapeOptions

export interface MediaMetadataUpdate {
  title?: string
  original_name?: string
  overview?: string
  poster_url?: string
  backdrop_url?: string
  year?: number
  release_date?: string
  rating?: number
  season_num?: number
  episode_num?: number
  /** 集号的小数部分（11.5 的 0.5）；与 episode_num 一起构成显示集号。 */
  episode_fraction?: number
  tmdb_id?: number
  bangumi_id?: number
  douban_id?: string
  thetvdb_id?: string
  languages?: string
  countries?: string
  genres?: string
  nsfw?: boolean
}

export interface LibraryWithPreview extends Library {
  total?: number
  cards?: SeriesCard[]
}

export const libraryAPI = {
  list: (options?: { includeHidden?: boolean; withPreview?: boolean; previewLimit?: number; ids?: string[] }) =>
    api
      .get<LibraryWithPreview[]>('/libraries', {
        params: {
          ...(options?.includeHidden ? { include_hidden: 1 } : {}),
          ...(options?.withPreview ? { with_preview: 1 } : {}),
          ...(options?.previewLimit ? { preview_limit: options.previewLimit } : {}),
          ...(options?.ids && options.ids.length > 0 ? { ids: options.ids.join(',') } : {}),
        },
      })
      .then((r) => r.data),

  listPreviews: (ids: string[], previewLimit = 10) => {
    if (ids.length === 0) return Promise.resolve<LibraryWithPreview[]>([])
    return api
      .get<LibraryWithPreview[]>('/libraries', {
        params: {
          with_preview: 1,
          include_total: 0,
          preview_limit: previewLimit,
          ids: ids.join(','),
        },
      })
      .then((r) => r.data)
  },

  get: (id: string, options?: { includeHidden?: boolean }) =>
    api
      .get<Library>(`/libraries/${id}`, {
        params: options?.includeHidden ? { include_hidden: 1 } : undefined,
      })
      .then((r) => r.data),

  create: (name: string, path: string, type: string) =>
    api.post<Library>('/libraries', { name, path, type }).then((r) => r.data),

  createWithRoots: (name: string, type: string, roots: LibraryRootInput[], coverURL = '') =>
    api.post<Library>('/libraries', { name, type, roots, cover_url: coverURL }).then((r) => r.data),

  createPerSubfolder: (parentPath: string, type: string, coverURL = '') =>
    api.post<{ libraries: Library[] }>('/libraries', { path: parentPath, type, cover_url: coverURL, create_per_subfolder: true }).then((r) => r.data),

  update: (
    id: string,
    payload: {
      cover_url?: string
      sort_order?: number | null
      carousel_enabled?: boolean | null
    },
  ) => api.patch<Library>(`/libraries/${id}`, payload).then((r) => r.data),

  reorder: (ids: string[]) => api.put('/libraries/reorder', { ids }).then((r) => r.data),

  remove: (id: string) => api.delete(`/libraries/${id}`).then((r) => r.data),

  listRoots: (id: string) => api.get<LibraryRoot[]>(`/libraries/${id}/roots`).then((r) => r.data),

  addRoot: (id: string, root: LibraryRootInput) =>
    api.post<LibraryRoot>(`/libraries/${id}/roots`, root).then((r) => r.data),

  updateRoot: (id: string, rootID: string, root: Partial<LibraryRootInput>) =>
    api.patch<LibraryRoot>(`/libraries/${id}/roots/${rootID}`, root).then((r) => r.data),

  removeRoot: (id: string, rootID: string) => api.delete(`/libraries/${id}/roots/${rootID}`).then((r) => r.data),

  scan: (id: string) =>
    api.post<ScanResult>(`/libraries/${id}/scan`, null, { timeout: BATCH_REQUEST_TIMEOUT }).then((r) => r.data),

  scanRoot: (id: string, rootID: string) =>
    api.post<ScanResult>(`/libraries/${id}/roots/${rootID}/scan`, null, { timeout: BATCH_REQUEST_TIMEOUT }).then((r) => r.data),

  scrape: (id: string, options?: ScrapeOptions) =>
    api.post(`/libraries/${id}/scrape`, options ?? null, { timeout: BATCH_REQUEST_TIMEOUT }).then((r) => r.data),

  listMedia: (
    id: string,
    page = 1,
    pageSize = 50,
    options?: {
      groupVersions?: boolean
      sort?: string
      order?: 'asc' | 'desc'
      filters?: LibraryFilterParams
    },
  ) =>
    api
      .get<MediaPage>(`/libraries/${id}/media`, {
        params: {
          page,
          page_size: pageSize,
          group_versions: options?.groupVersions === false ? 0 : undefined,
          sort: options?.sort,
          order: options?.order,
          ...toFilterQuery(options?.filters ?? EMPTY_LIBRARY_FILTERS),
        },
        timeout: LONG_REQUEST_TIMEOUT,
      })
      .then((r) => r.data),

  /** 媒体库筛选面板的可选项：类型清单与年份区间。 */
  facets: (id: string) =>
    api
      .get<LibraryFacets>(`/libraries/${id}/facets`, { timeout: LONG_REQUEST_TIMEOUT })
      .then((r) => r.data),

  /** 「随便看看」：按同一套筛选条件随机取一条，无命中时抛 404。 */
  random: (id: string, filters?: LibraryFilterParams) =>
    api
      .get<Media>(`/libraries/${id}/random`, {
        params: toFilterQuery(filters ?? EMPTY_LIBRARY_FILTERS),
        timeout: LONG_REQUEST_TIMEOUT,
      })
      .then((r) => r.data),

  listSeries: (
    id: string,
    page = 1,
    pageSize = 500,
    options?: {
      sort?: string
      order?: 'asc' | 'desc'
      filters?: LibraryFilterParams
    },
  ) =>
    api
      .get<SeriesPage>(`/libraries/${id}/series`, {
        params: {
          page,
          page_size: pageSize,
          sort: options?.sort,
          order: options?.order,
          ...toFilterQuery(options?.filters ?? EMPTY_LIBRARY_FILTERS),
        },
        timeout: LONG_REQUEST_TIMEOUT,
      })
      .then((r) => r.data),

  listSeriesEpisodes: (id: string, key: string) =>
    api
      .get<{ items: Media[]; total: number }>(`/libraries/${id}/series/episodes`, {
        params: { key },
        timeout: LONG_REQUEST_TIMEOUT,
      })
      .then((r) => r.data),
}

export const mediaAPI = {
  recent: (limit = 24) =>
    api.get<SeriesCard[]>('/media/recent', { params: { limit } }).then((r) => r.data),

  search: (q: string, limit = 50, options?: { groupSeries?: boolean }) =>
    api
      .get<MediaSearchPage>('/media', {
        params: {
          q,
          limit,
          ...(options?.groupSeries ? { group_series: 1 } : {}),
        },
      })
      .then((r) => r.data),

  searchPage: (q: string, page = 1, pageSize = 50, options?: {
    groupVersions?: boolean
    groupSeries?: boolean
    libraryId?: string
    yearMin?: number
    yearMax?: number
    genres?: string[]
    sort?: 'title_asc' | 'year_desc' | 'rating_desc'
  }) =>
    api
      .get<MediaSearchPage>('/media', {
        params: {
          q,
          page,
          page_size: pageSize,
          group_versions: options?.groupVersions === false ? 0 : undefined,
          ...(options?.groupSeries ? { group_series: 1 } : {}),
          ...(options?.libraryId ? { library_id: options.libraryId } : {}),
          ...(options?.yearMin ? { year_min: options.yearMin } : {}),
          ...(options?.yearMax ? { year_max: options.yearMax } : {}),
          ...(options?.genres?.length ? { genre: options.genres } : {}),
          ...(options?.sort ? { sort: options.sort } : {}),
        },
        timeout: LONG_REQUEST_TIMEOUT,
      })
      .then((r) => r.data),

  get: (id: string) => api.get<Media>(`/media/${id}`).then((r) => r.data),

  playbackInfo: (id: string, quality?: number) =>
    api
      .get<PlaybackInfo>(`/media/${id}/playback`, {
        params: quality && quality > 0 ? { quality } : undefined,
      })
      .then((r) => r.data),

  startCloudTranscode: (id: string, definition: number) =>
    api
      .post<PlaybackInfo>(`/media/${id}/transcode`, { definition })
      .then((r) => r.data),

  getEpisodes: (id: string) =>
    api.get<{ items: Media[]; total: number }>(`/media/${id}/episodes`).then((r) => r.data),

  /** 剧照墙：目录里的 extrafanart / <stem>-fanart.jpg，没有时返回空数组。 */
  photos: (id: string) =>
    api
      .get<{ items: MediaPhoto[] }>(`/media/${id}/photos`)
      .then((r) => r.data.items ?? []),

  updateMetadata: (id: string, payload: MediaMetadataUpdate) =>
    api.patch<Media>(`/media/${id}/metadata`, payload, { timeout: LONG_REQUEST_TIMEOUT }).then((r) => r.data),

  manualScrapeSearch: (id: string, params: { query: string; provider?: string; media_type?: string }) =>
    api
      .get<{ items: ManualScrapeCandidate[] }>(`/media/${id}/scrape/search`, { params })
      .then((r) => r.data.items),

  applyManualScrape: (id: string, match: ManualScrapeCandidate, options?: ManualScrapeApplyOptions) =>
    api
      .post<Media>(
        `/media/${id}/scrape/apply`,
        episodeImageOption(options) === undefined ? match : { ...match, episode_images: episodeImageOption(options) },
        { timeout: LONG_REQUEST_TIMEOUT },
      )
      .then((r) => r.data),

  applyManualScrapeBatch: (mediaIDs: string[], match: ManualScrapeCandidate, options?: ManualScrapeApplyOptions) =>
    api
      .post<{ applied: number; errors?: string[] }>(
        '/media/scrape/apply',
        { media_ids: mediaIDs, match, episode_images: episodeImageOption(options) },
        { timeout: BATCH_REQUEST_TIMEOUT },
      )
      .then((r) => r.data),

  delete: (id: string, options?: { deleteFiles?: boolean }) =>
    api
      .delete(`/media/${id}`, {
        params: options?.deleteFiles ? { delete_files: true } : undefined,
      })
      .then((r) => r.data),

  exportNFO: (id: string) =>
    api.post<{ path: string }>(`/media/${id}/nfo`).then((r) => r.data),

  exportLibraryNFO: (id: string) =>
    api.post<{ written: number }>(`/libraries/${id}/nfo`).then((r) => r.data),
}

function episodeImageOption(options?: ScrapeOptions): boolean | undefined {
  return options?.episode_images ?? options?.episode_artwork
}
