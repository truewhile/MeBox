import type { MediaPerson } from './person'

/** 同一部片的分段（cd2 / Part2 …）。id 用于走现有 /play/:id 播放。 */
export interface MediaPart {
  id: string
  name: string
  path: string
  index: number
}

export interface Media {
  id: string
  availability_state?: 'available' | 'missing' | string
  missing_since?: string
  library_id: string
  library_root_id?: string
  library_name?: string
  library_path?: string
  display_library_id?: string
  display_library_name?: string
  display_library_path?: string
  series_id?: string
  title: string
  original_name?: string
  episode_title?: string
  path: string
  relative_path?: string
  size_bytes: number
  duration_sec: number
  width: number
  height: number
  video_codec?: string
  audio_codec?: string
  container?: string
  poster_url?: string
  backdrop_url?: string
  overview?: string
  rating: number
  year: number
  release_date?: string
  season_num: number
  episode_num: number
  /** 集号的小数部分（S01E11.5 → 0.5）；没有小数时缺省。 */
  episode_fraction?: number
  scrape_status: string
  tmdb_id: number
  bangumi_id: number
  douban_id?: string
  thetvdb_id?: string
  languages?: string
  countries?: string
  genres?: string
  nsfw: boolean
  strm_url?: string
  file_hash?: string
  file_id?: string
  is_duplicate?: boolean
  duplicate_of?: string
  versions?: Media[]
  /** 多段：同 PartGroup 的全部分段（cd2 / Part2 …），只有真多段时后端才返回。 */
  parts?: MediaPart[]
  part_group?: string
  part_index?: number
  is_primary?: boolean
  /** 演职人员（后端回填；老数据可能没有该字段）。 */
  people?: MediaPerson[]
  created_at: string
  updated_at: string
}

export interface Playlist {
  id: string
  user_id: string
  name: string
  is_public: boolean
  created_at: string
  updated_at: string
}
