// 人物（演员 / 导演 / 编剧）相关类型，字段与后端 /api/persons 契约保持一致。

/** 人物列表项：GET /api/persons 的 items 元素。 */
export interface Person {
  id: string
  name: string
  profile_url?: string
  overview?: string
  birthday?: string
  place_of_birth?: string
  known_for?: string
}

/** 人物参演作品：GET /api/persons/:id 的 credits 元素。 */
export interface Credit {
  media_id: string
  title: string
  poster_url?: string
  year?: number
  type?: string
  character?: string
}

/** 媒体详情里的演职人员条目：Media.people 的元素。 */
export interface MediaPerson {
  id: string
  name: string
  /** cast / crew，后端 media_people.kind 原样下发。 */
  kind?: 'cast' | 'crew'
  role?: 'Actor' | 'Director' | 'Writer' | 'Producer'
  character?: string
  profile_url?: string
  /**
   * 本地已下载的头像文件绝对路径（persons.avatar_path）。
   * 可选：后端尚未下发该字段时为空，前端按「没有头像」处理。
   */
  avatar_path?: string
}

/** GET /api/persons/:id 的响应：人物本身 + 参演作品。 */
export interface PersonDetail extends Person {
  credits: Credit[]
}

/** GET /api/persons 的分页响应。 */
export interface PersonListResponse {
  items: Person[]
  total: number
}
