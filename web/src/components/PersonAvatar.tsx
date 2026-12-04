import { useState } from 'react'
import clsx from 'clsx'

import { ARTWORK, imageURL } from '../api/client'
import { personImageURL } from '../api/person'

type PersonAvatarProps = {
  id: string
  name: string
  /** 后端返回的原始头像地址；人物图接口取不到时用它兜底。 */
  profileUrl?: string
  /** circle：圆形头像（演职人员横排）；square：2:3 竖版大头像（人物页）。 */
  shape?: 'circle' | 'square'
  /** 请求档位：portrait 用详情大图，avatar 用小头像缓存。 */
  variant?: 'avatar' | 'portrait'
  className?: string
}

/**
 * 人物头像：/api/persons/:id/image → profile_url → 首字母占位，三级降级。
 *
 * 尺寸由父容器决定（父级给宽高 + overflow-hidden + 圆角），组件只负责填满。
 * 换了人物（路由参数变化）必须传 key={id}，否则内部的失败计数不会重置。
 */
export function PersonAvatar({
  id,
  name,
  profileUrl,
  shape = 'circle',
  variant = 'avatar',
  className,
}: PersonAvatarProps) {
  const [failedCount, setFailedCount] = useState(0)
  const artwork = variant === 'portrait' ? ARTWORK.posterDetail : ARTWORK.posterTiny
  const sources = [personImageURL(id, artwork)]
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
