import { Link } from 'react-router-dom'

import { PersonAvatar } from '../components/PersonAvatar'
import type { MediaPerson } from '../types'

const ROLE_LABELS: Record<string, string> = {
  Actor: '演员',
  Director: '导演',
  Writer: '编剧',
  Producer: '制片',
}

/** 刮削没匹配到人名时后端写的占位名；命中就不渲染（忽略大小写与首尾空白）。 */
const PLACEHOLDER_NAMES = new Set(['未知演员', '未知', 'unknown'])

function isPlaceholderName(name?: string): boolean {
  return PLACEHOLDER_NAMES.has((name ?? '').trim().toLowerCase())
}

/** 有没有任何头像来源：本地头像文件（avatar_path）或远端地址（profile_url）。 */
function hasAvatarSource(person: MediaPerson): boolean {
  return Boolean(person.avatar_path?.trim() || person.profile_url?.trim())
}

/**
 * 媒体详情页的演职人员横排：方形头像 + 姓名 + 角色名，点击进 /persons/:id。
 * 用方形而不是圆形：人物照多是竖构图，圆形裁切会把头部切掉。
 * 没有 people 数据（老数据 / 刮削未回填）时整块不渲染，避免留白。
 *
 * 演员还要求至少有一个头像来源（avatar_path / profile_url）才渲染：
 * 实测库内 14221 人里 82% 没头像，全铺出来就是一排首字母方块，真脸全被挤到滚动条外，
 * 而这些方块点进去也只是一页同样没图的空白。
 * 导演 / 编剧不受头像限制——名字本身就是信息，与有没有照片无关。
 *
 * crew 一律放行，判断用 kind 而不是 role：后端 mediaPersonRole 会把 Director / Writer
 * 之外的职务（Producer、摄影、音乐、剪辑…）统一映射成 "Producer"，只按 role 判断会把
 * 这一整类 crew 一起隐藏。role 白名单只作 kind 缺失时的兜底。
 */
export function MediaDetailCast({ people }: { people?: MediaPerson[] }) {
  const visible = (people ?? []).filter((person) => {
    if (isPlaceholderName(person.name)) return false
    const isCrew = person.kind === 'crew' || person.role === 'Director' || person.role === 'Writer'
    return isCrew || hasAvatarSource(person)
  })
  if (visible.length === 0) return null

  return (
    <section className="space-y-3">
      <h3 className="text-xs font-bold uppercase tracking-widest text-brand-500">演职人员</h3>
      <div className="-mx-1 flex gap-4 overflow-x-auto px-1 pb-1">
        {visible.map((person) => {
          const label = person.character?.trim() || ROLE_LABELS[person.role ?? ''] || ''
          return (
            <Link
              key={`${person.id}-${person.role ?? 'cast'}`}
              to={`/persons/${person.id}`}
              className="group w-20 shrink-0 text-center"
            >
              <div className="mx-auto aspect-[2/3] w-16 overflow-hidden rounded-lg border border-[var(--app-border)] bg-[var(--app-hover)]">
                <PersonAvatar
                  id={person.id}
                  name={person.name}
                  profileUrl={person.profile_url}
                  avatarPath={person.avatar_path}
                  shape="square"
                />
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
