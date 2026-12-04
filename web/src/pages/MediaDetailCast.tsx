import { Link } from 'react-router-dom'

import { PersonAvatar } from '../components/PersonAvatar'
import type { MediaPerson } from '../types'

const ROLE_LABELS: Record<string, string> = {
  Actor: '演员',
  Director: '导演',
  Writer: '编剧',
}

/**
 * 媒体详情页的演职人员横排：方形头像 + 姓名 + 角色名，点击进 /persons/:id。
 * 用方形而不是圆形：人物照多是竖构图，圆形裁切会把头部切掉。
 * 没有 people 数据（老数据 / 刮削未回填）时整块不渲染，避免留白。
 */
export function MediaDetailCast({ people }: { people?: MediaPerson[] }) {
  if (!people || people.length === 0) return null

  return (
    <section className="space-y-3">
      <h3 className="text-xs font-bold uppercase tracking-widest text-brand-500">演职人员</h3>
      <div className="-mx-1 flex gap-4 overflow-x-auto px-1 pb-1">
        {people.map((person) => {
          const label = person.character?.trim() || ROLE_LABELS[person.role ?? ''] || ''
          return (
            <Link
              key={`${person.id}-${person.role ?? 'cast'}`}
              to={`/persons/${person.id}`}
              className="group w-20 shrink-0 text-center"
            >
              <div className="mx-auto aspect-[2/3] w-16 overflow-hidden rounded-lg border border-[var(--app-border)] bg-[var(--app-hover)]">
                <PersonAvatar id={person.id} name={person.name} profileUrl={person.profile_url} shape="square" />
              </div>
              <p className="mt-2 line-clamp-2 text-xs font-bold leading-tight text-[var(--app-text)] transition-colors group-hover:text-brand-500">
                {person.name}
              </p>
              {label && (
                <p title={label} className="truncate text-[10px] font-semibold text-[var(--app-muted)]">
                  {label}
                </p>
              )}
            </Link>
          )
        })}
      </div>
    </section>
  )
}
