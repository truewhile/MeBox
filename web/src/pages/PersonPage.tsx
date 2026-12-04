import { useCallback, useEffect, useMemo, useState, type ReactNode } from 'react'
import { Link, useParams } from 'react-router-dom'
import { Calendar, Film, MapPin } from 'lucide-react'

import { ARTWORK, imageURL } from '../api/client'
import { personAPI } from '../api/person'
import { PageBackButton } from '../components/PageBackButton'
import { PersonAvatar } from '../components/PersonAvatar'
import type { Credit, PersonDetail } from '../types'

/**
 * 人物详情页 /persons/:id。
 *
 * 布局照媒体详情页：左竖版大头像 + 右侧姓名/简介/生日/出生地，
 * 下方参演作品网格（海报 + 标题 + 年份 + 角色），点击进 /media/:id。
 */
export function PersonPage() {
  const { id = '' } = useParams()
  const [person, setPerson] = useState<PersonDetail | null>(null)
  const [loading, setLoading] = useState(true)
  const [failed, setFailed] = useState(false)

  const load = useCallback(async () => {
    if (!id) return
    setLoading(true)
    setFailed(false)
    try {
      setPerson(await personAPI.get(id))
    } catch {
      setPerson(null)
      setFailed(true)
    } finally {
      setLoading(false)
    }
  }, [id])

  useEffect(() => {
    void load()
  }, [load])

  // 有年份的按年份倒序排前面，没有年份的沉底；同年按片名稳定排序。
  const credits = useMemo(() => {
    const list = person?.credits ?? []
    return [...list].sort((a, b) => {
      const ay = a.year ?? 0
      const by = b.year ?? 0
      if (ay !== by) return by - ay
      return a.title.localeCompare(b.title, 'zh-Hans-CN')
    })
  }, [person?.credits])

  if (loading) {
    return (
      <div className="flex items-center justify-center py-40">
        <div className="h-8 w-8 animate-spin rounded-full border-4 border-gray-100 border-t-gray-900" />
      </div>
    )
  }

  if (!person) {
    return (
      <div className="space-y-4 py-12 text-center">
        <PageBackButton label="返回上一页" className="mx-auto" />
        <div className="rounded-2xl border border-[var(--app-border)] bg-[var(--app-panel)] py-16">
          <p className="text-[var(--app-muted)]">{failed ? '人物不存在或已被移除' : '暂无数据'}</p>
        </div>
      </div>
    )
  }

  return (
    <div className="space-y-6">
      <PageBackButton label="返回上一页" />

      <div className="relative overflow-hidden rounded-3xl border border-[var(--app-border)] bg-[var(--app-panel)] shadow-[0_1px_3px_rgba(0,0,0,0.01),0_1px_2px_rgba(0,0,0,0.015)]">
        <div className="flex flex-col gap-8 p-6 sm:p-10 md:flex-row md:items-start lg:gap-12">
          <div className="mx-auto w-40 shrink-0 sm:w-52 md:mx-0">
            <div className="aspect-[2/3] w-full overflow-hidden rounded-2xl border border-[var(--app-border)] bg-[var(--app-panel-soft)] shadow-md">
              <PersonAvatar
                key={person.id}
                id={person.id}
                name={person.name}
                profileUrl={person.profile_url}
                shape="square"
                variant="portrait"
              />
            </div>
          </div>

          <div className="min-w-0 flex-1 space-y-5">
            <div className="space-y-3">
              <h1 className="font-display text-3xl font-extrabold leading-tight tracking-tight text-[var(--app-text)] sm:text-4xl">
                {person.name}
              </h1>
              {person.known_for && (
                <p className="text-sm font-semibold text-[var(--app-muted)]">
                  代表作品：{person.known_for}
                </p>
              )}
              <div className="flex flex-wrap items-center gap-2">
                {person.birthday && (
                  <MetaChip icon={<Calendar size={13} className="text-brand-500" />} text={person.birthday} />
                )}
                {person.place_of_birth && (
                  <MetaChip icon={<MapPin size={13} className="text-brand-500" />} text={person.place_of_birth} />
                )}
                {credits.length > 0 && (
                  <MetaChip
                    icon={<Film size={13} className="text-brand-500" />}
                    text={`${credits.length} 部作品`}
                    tone="brand"
                  />
                )}
              </div>
            </div>

            {person.overview && (
              <div className="space-y-2 rounded-2xl border border-[var(--app-border)] bg-[var(--app-panel-soft)] p-5">
                <h3 className="text-xs font-bold uppercase tracking-widest text-brand-500">人物简介</h3>
                <p className="whitespace-pre-line text-sm font-semibold leading-relaxed text-[var(--app-subtle)]">
                  {person.overview}
                </p>
              </div>
            )}
          </div>
        </div>
      </div>

      <section className="space-y-4">
        <div className="flex items-end justify-between gap-3">
          <h2 className="font-display text-xl font-bold text-[var(--app-text)] sm:text-2xl">参演作品</h2>
          {credits.length > 0 && (
            <span className="text-2xs font-bold uppercase tracking-wider text-[var(--app-muted)]">
              共 {credits.length} 部
            </span>
          )}
        </div>

        {credits.length === 0 ? (
          <div className="rounded-2xl border border-[var(--app-border)] bg-[var(--app-panel)] py-12 text-center">
            <p className="text-sm text-[var(--app-muted)]">暂无关联作品</p>
          </div>
        ) : (
          <div className="grid grid-cols-2 gap-3 sm:grid-cols-3 sm:gap-4 md:grid-cols-4 lg:grid-cols-5 xl:grid-cols-6">
            {credits.map((credit) => (
              <CreditCard key={`${credit.media_id}-${credit.character ?? ''}`} credit={credit} personId={person.id} />
            ))}
          </div>
        )}
      </section>
    </div>
  )
}

function CreditCard({ credit, personId }: { credit: Credit; personId: string }) {
  return (
    <Link
      to={`/media/${credit.media_id}`}
      state={{ from: `/persons/${personId}` }}
      className="group block"
    >
      <div className="aspect-[2/3] w-full overflow-hidden rounded-2xl border border-[var(--app-border)] bg-[var(--app-panel-soft)] transition-transform duration-300 group-hover:-translate-y-1">
        {credit.poster_url ? (
          <img
            src={imageURL(credit.poster_url, undefined, ARTWORK.posterCard)}
            alt={credit.title}
            loading="lazy"
            decoding="async"
            referrerPolicy="no-referrer"
            className="h-full w-full object-cover object-center transition-transform duration-500 group-hover:scale-105"
          />
        ) : (
          <div className="flex h-full w-full flex-col items-center justify-center gap-2 text-[var(--app-muted)]">
            <Film size={26} className="stroke-[1.5]" />
            <span className="text-[10px] font-bold uppercase tracking-wider">无海报</span>
          </div>
        )}
      </div>
      <div className="space-y-0.5 pt-2">
        <p className="line-clamp-2 text-[13px] font-bold leading-snug text-[var(--app-text)] transition-colors group-hover:text-brand-500">
          {credit.title}
        </p>
        <p className="truncate text-2xs font-bold uppercase tracking-wider text-[var(--app-muted)]">
          {credit.year && credit.year > 0 ? credit.year : '未知年份'}
          {credit.type ? ` · ${credit.type}` : ''}
        </p>
        {credit.character && (
          <p className="truncate text-xs text-[var(--app-subtle)]">饰 {credit.character}</p>
        )}
      </div>
    </Link>
  )
}

function MetaChip({ icon, text, tone = 'neutral' }: { icon: ReactNode; text: string; tone?: 'neutral' | 'brand' }) {
  return (
    <span
      className={
        'inline-flex h-7 max-w-full items-center gap-1.5 rounded-lg border px-2.5 text-2xs font-bold uppercase tracking-wide ' +
        (tone === 'brand'
          ? 'border-brand-100/50 bg-brand-50 text-brand-700'
          : 'border-[var(--app-border)] bg-[var(--app-hover)] text-[var(--app-subtle)]')
      }
    >
      {icon}
      <span className="truncate">{text}</span>
    </span>
  )
}
