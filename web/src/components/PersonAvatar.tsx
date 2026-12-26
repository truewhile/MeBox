import { useState } from 'react'
import clsx from 'clsx'

import { ARTWORK, imageURL } from '../api/client'
import { personImageURL } from '../api/person'

type PersonAvatarProps = {
  id: string
  name: string
  /** 本地已下载的头像文件绝对路径（persons.avatar_path）；有就优先用它。 */
  avatarPath?: string
  /** 后端返回的原始头像地址；人物图接口取不到时用它兜底。 */
  profileUrl?: string
  /** circle：圆形头像（演职人员横排）；square：2:3 竖版大头像（人物页）。 */
  shape?: 'circle' | 'square'
  /** 请求档位：portrait 用详情大图，avatar 用小头像缓存。 */
  variant?: 'avatar' | 'portrait'
  className?: string
}

/**
 * 人物头像：本地头像文件（avatar_path）→ /api/persons/:id/image → profile_url → 首字母占位。
 *
 * avatar_path 是服务端的本地绝对路径，交给 /api/img 代理读盘（ImageProxy 认本地路径，
 * 且只允许 DataDir / 缓存 / 媒体库根下的文件），同样能吃到按档位缩放后的磁盘缓存；
 * 文件被删或不在白名单内时代理会退占位图，onError 继续往下一条降级。
 *
 * 尺寸由父容器决定（父级给宽高 + overflow-hidden + 圆角），组件只负责填满。
 * 换了人物（路由参数变化）必须传 key={id}，否则内部的失败计数不会重置。
 */
export function PersonAvatar({
  id,
  name,
  avatarPath,
  profileUrl,
  shape = 'circle',
  variant = 'avatar',
  className,
}: PersonAvatarProps) {
  const [failedCount, setFailedCount] = useState(0)
  const artwork = variant === 'portrait' ? ARTWORK.posterDetail : ARTWORK.posterTiny
  const sources: string[] = []
  const localAvatar = avatarPath?.trim()
  if (localAvatar) {
    const proxied = imageURL(localAvatar, undefined, artwork)
    if (proxied) sources.push(proxied)
  }
  sources.push(personImageURL(id, artwork))
  if (profileUrl) {
    // 走图片代理能吃到缓存，但代理会拒绝内网地址（如局域网 Emby），
    // 所以再补一条原样直连：代理失败时浏览器直接取远端图。
    const proxied = imageURL(profileUrl, undefined, artwork)
    if (proxied && proxied !== profileUrl) sources.push(proxied)
    sources.push(profileUrl)
  }
  const src = sources[failedCount]
  const initial = name.trim().charAt(0).toUpperCase() || '?'

  if (!src) {
    return (
      <div
        className={clsx(
          'flex h-full w-full items-center justify-center',
          shape === 'square' ? 'bg-[var(--app-panel-soft)] p-3' : 'bg-[var(--app-hover)]',
          className,
        )}
      >
        <span
          className={clsx(
            'flex items-center justify-center rounded-full bg-gradient-to-br from-brand-100 to-brand-200 font-display font-extrabold text-brand-700',
            variant === 'portrait' ? 'h-28 w-28 text-4xl' : 'h-full w-full text-lg',
          )}
        >
          {initial}
        </span>
      </div>
    )
  }

  return (
    <img
      src={src}
      alt={name}
      loading="lazy"
      decoding="async"
      referrerPolicy="no-referrer"
      onError={() => setFailedCount((count) => count + 1)}
      className={clsx('h-full w-full object-cover object-center', className)}
    />
  )
}
