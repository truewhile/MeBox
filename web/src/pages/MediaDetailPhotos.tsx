import { useEffect, useState } from 'react'

import { ARTWORK, imageURL } from '../api/client'
import { mediaAPI, type MediaPhoto } from '../api/library'
import type { Media } from '../types'

type MediaDetailPhotosProps = {
  media: Media
}

/**
 * 详情页剧照墙：一张大图 + 一条可横向滚动的缩略图条。
 *
 * 数据来自后端 /api/media/:id/photos（磁盘上的 extrafanart/*.jpg 与
 * <stem>-fanart.jpg），没有剧照时整个区块不渲染 —— 不留一条空框。
 * 缩略图条用固定宽度 + overflow-x-auto，窄屏可以横向滑，宽屏自然铺满。
 */
export function MediaDetailPhotos({ media }: MediaDetailPhotosProps) {
  const [photos, setPhotos] = useState<MediaPhoto[]>([])
  const [selected, setSelected] = useState(0)

  useEffect(() => {
    let alive = true
    setPhotos([])
    setSelected(0)
    mediaAPI
      .photos(media.id)
      .then((items) => {
        if (alive) setPhotos(items)
      })
      // 剧照是展示增强：接口挂了就当没有剧照，不弹错误打断详情页。
      .catch(() => undefined)
    return () => {
      alive = false
    }
  }, [media.id])

  if (photos.length === 0) return null

  const current = photos[Math.min(selected, photos.length - 1)]

  return (
    <div className="space-y-3">
      <div className="overflow-hidden rounded-2xl border border-gray-200 bg-gray-50">
        <img
          src={imageURL(current.url, current.version || media.updated_at, ARTWORK.backdropHero)}
          alt={current.name}
          decoding="async"
          className="aspect-[16/9] w-full object-cover"
          referrerPolicy="no-referrer"
        />
      </div>
      {photos.length > 1 && (
        <div className="flex gap-2 overflow-x-auto pb-1">
          {photos.map((photo, index) => (
            <button
              key={photo.url}
              type="button"
              onClick={() => setSelected(index)}
              className={
                'h-16 w-28 shrink-0 overflow-hidden rounded-xl border-2 transition-colors ' +
                (index === selected ? 'border-brand-500' : 'border-transparent hover:border-gray-300')
              }
              title={photo.name}
            >
              <img
                src={imageURL(photo.url, photo.version || media.updated_at, ARTWORK.backdropStrip)}
                alt={photo.name}
                loading="lazy"
                decoding="async"
                className="h-full w-full object-cover"
                referrerPolicy="no-referrer"
              />
            </button>
          ))}
        </div>
      )}
    </div>
  )
}
