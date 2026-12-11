import { Link } from 'react-router-dom'

import type { Media } from '../types'

type MediaDetailPartsProps = {
  media: Media
}

/**
 * 「共 N 段」：同一部片被拆成 cd2 / Part2 等多个文件时，详情页给出分段入口。
 *
 * 列表与计数只显示主段（后端 is_primary=1），分段仍各自是一条 media 行，
 * 所以这里复用现有播放路由 /play/:id，播放器不需要任何改动。
 * 只有一段（或后端没返回 parts）时整块不渲染。
 */
export function MediaDetailParts({ media }: MediaDetailPartsProps) {
  const parts = media.parts ?? []
  if (parts.length < 2) return null

  return (
    <div className="space-y-2">
      <div className="flex flex-wrap items-center gap-2">
        <span className="text-xs font-bold uppercase tracking-widest text-brand-500">
          共 {parts.length} 段
        </span>
        <span className="text-2xs font-semibold text-gray-500">点击分段直接播放</span>
      </div>
      <div className="flex flex-wrap gap-1.5">
        {parts.map((part) => {
          const active = part.id === media.id
          return (
            <Link
              key={part.id}
              to={`/play/${part.id}`}
              state={{ from: `/media/${media.id}` }}
              title={part.name}
              className={
                'inline-flex h-8 items-center rounded-lg border px-2.5 text-2xs font-bold uppercase tracking-wide transition-colors ' +
                (active
                  ? 'border-brand-500 bg-brand-50 text-brand-700'
                  : 'border-gray-200/60 bg-gray-100 text-gray-600 hover:border-brand-500 hover:text-brand-700')
              }
            >
              第 {part.index} 段
            </Link>
          )
        })}
      </div>
    </div>
  )
}
