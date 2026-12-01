import { useCallback, useEffect, useState } from 'react'

import {
  loadSubtitleDelays,
  normalizeSubtitleDelay,
  saveSubtitleDelays,
} from '../utils/subtitleDisplay'

type SubtitleDelayControls = {
  /** 当前轨道的延迟（秒）：正数让字幕更晚出现，负数更早出现。 */
  delay: number
  /** 在当前值上加减一段（秒）。超出范围会自动夹住，跨过 0 就成了负延迟。 */
  stepDelay: (delta: number) => void
  /** 把当前轨道恢复成 0（不延迟）。 */
  resetDelay: () => void
}

/**
 * 按轨道记住「字幕延迟」。
 *
 * 错位的根源通常是某一个字幕文件自己的时间轴，所以延迟按「媒体 + 轨道」分开存在
 * 本地：换一条轨道不会莫名其妙沿用上一条的偏移，同一集回头再看时偏移还在。
 * `trackKey` 为 null（没选字幕）时延迟恒为 0，调整请求直接忽略。
 */
export function useSubtitleDelay(trackKey: string | null): SubtitleDelayControls {
  const [delays, setDelays] = useState<Record<string, number>>(loadSubtitleDelays)
  const delay = trackKey ? normalizeSubtitleDelay(delays[trackKey]) : 0

  // 只在真正变化时落盘：初始化时写回同一份内容没有意义。
  useEffect(() => {
    saveSubtitleDelays(delays)
  }, [delays])

  const stepDelay = useCallback(
    (delta: number) => {
      if (!trackKey || !Number.isFinite(delta)) return
      setDelays((current) => {
        const previous = normalizeSubtitleDelay(current[trackKey])
        const next = normalizeSubtitleDelay(previous + delta)
        if (next === previous) return current
        const updated = { ...current }
        if (next === 0) delete updated[trackKey]
        else updated[trackKey] = next
        return updated
      })
    },
    [trackKey],
  )

  const resetDelay = useCallback(() => {
    if (!trackKey) return
    setDelays((current) => {
      if (!(trackKey in current)) return current
      const updated = { ...current }
      delete updated[trackKey]
      return updated
    })
  }, [trackKey])

  return { delay, stepDelay, resetDelay }
}
