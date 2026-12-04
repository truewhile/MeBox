import { api, imageURL, type ImageURLOptions } from './client'
import type { PersonDetail, PersonListResponse } from '../types/person'

/** 人物列表默认每页条数，与后端 limit 默认值保持一致。 */
export const PERSON_PAGE_SIZE = 24

export const personAPI = {
  /** 人物搜索 / 列表：query 为空时按后端默认顺序分页。 */
  list: (params: { query?: string; page?: number; limit?: number } = {}) =>
    api
      .get<PersonListResponse>('/persons', {
        params: {
          query: params.query?.trim() || undefined,
          page: params.page ?? 1,
          limit: params.limit ?? PERSON_PAGE_SIZE,
        },
      })
      .then((r) => r.data),

  /** 人物详情（含参演作品 credits）。 */
  get: (id: string) => api.get<PersonDetail>(`/persons/${id}`).then((r) => r.data),
}

/**
 * 人物头像地址：走同源的 /api/persons/:id/image。
 * <img> 发不了 Authorization 头，所以复用 imageURL 把 token 拼进查询串；
 * options 传 ARTWORK 档位即可命中服务端同一份缩略图缓存。
 */
export function personImageURL(id: string, options?: ImageURLOptions): string {
  return imageURL(`/api/persons/${encodeURIComponent(id)}/image`, undefined, options)
}
