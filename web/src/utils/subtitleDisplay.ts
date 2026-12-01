import type { CSSProperties } from 'react'

export type SubtitlePosition = 'auto' | 'bottom' | 'lower' | 'middle' | 'top'
export type SubtitleStylePreset = 'shadow' | 'outline' | 'box'

export const SUBTITLE_POSITION_OPTIONS: Array<[SubtitlePosition, string]> = [
  ['auto', '默认位置'],
  ['bottom', '贴底'],
  ['lower', '下方'],
  ['middle', '居中'],
  ['top', '顶部'],
]

export const SUBTITLE_STYLE_OPTIONS: Array<[SubtitleStylePreset, string]> = [
  ['shadow', '柔和阴影'],
  ['outline', '黑边描边'],
  ['box', '半透明底衬'],
]

/**
 * 字幕延迟（秒）的可调范围。偏移本身是为了救「时间轴错位的字幕」，
 * 超过半分钟基本已经不是延迟能解决的问题，顺手挡住手滑输入的离谱值。
 */
export const SUBTITLE_DELAY_LIMIT = 30

/**
 * 字幕延迟的快捷步进（秒）。正数让字幕更晚出现，负数让字幕更早出现；
 * 0.1 用来微调，0.5 / 1 用来快速追上整段错位。
 */
export const SUBTITLE_DELAY_STEPS = [-1, -0.5, -0.1, 0.1, 0.5, 1] as const

const POSITION_KEY = 'mebox.subtitle.position'
const STYLE_KEY = 'mebox.subtitle.style'
const DELAY_KEY = 'mebox.subtitle.delays'

/**
 * 每条字幕轨道单独记延迟：错位的根源是这个字幕文件自己的时间轴，
 * 换一条轨道时不应该沿用上一条的偏移量。内嵌轨道的 path 是 `embedded:N`，
 * 只在本文件内唯一，所以 key 里要带上媒体 ID。
 */
export function subtitleTrackDelayKey(mediaId: string, trackPath: string): string {
  return `${mediaId}|${trackPath}`
}

/** 把任意输入归一成以 0.1 秒为步进、落在 ±SUBTITLE_DELAY_LIMIT 内的延迟值。 */
export function normalizeSubtitleDelay(value: unknown): number {
  const parsed = typeof value === 'number' ? value : Number(value)
  if (!Number.isFinite(parsed)) return 0
  const clamped = Math.min(SUBTITLE_DELAY_LIMIT, Math.max(-SUBTITLE_DELAY_LIMIT, parsed))
  return Math.round(clamped * 10) / 10
}

/** 延迟值的展示文案：`+0.5 秒` / `-1.2 秒` / `0.0 秒`。 */
export function formatSubtitleDelay(delay: number): string {
  const normalized = normalizeSubtitleDelay(delay)
  if (normalized === 0) return '0.0 秒'
  const sign = normalized > 0 ? '+' : '-'
  return `${sign}${Math.abs(normalized).toFixed(1)} 秒`
}

/** 读取所有轨道已保存的延迟；坏数据直接丢弃，不影响字幕正常显示。 */
export function loadSubtitleDelays(): Record<string, number> {
  if (typeof window === 'undefined') return {}
  try {
    const raw = window.localStorage.getItem(DELAY_KEY)
    if (!raw) return {}
    const parsed: unknown = JSON.parse(raw)
    if (!parsed || typeof parsed !== 'object' || Array.isArray(parsed)) return {}
    const delays: Record<string, number> = {}
    for (const [key, value] of Object.entries(parsed as Record<string, unknown>)) {
      const delay = normalizeSubtitleDelay(value)
      if (delay !== 0) delays[key] = delay
    }
    return delays
  } catch {
    return {}
  }
}

export function saveSubtitleDelays(delays: Record<string, number>): void {
  try {
    const compact: Record<string, number> = {}
    for (const [key, value] of Object.entries(delays)) {
      const delay = normalizeSubtitleDelay(value)
      if (delay !== 0) compact[key] = delay
    }
    window.localStorage.setItem(DELAY_KEY, JSON.stringify(compact))
  } catch {
    // localStorage may be unavailable in private mode; the player still works.
  }
}

export function normalizeSubtitlePosition(value: unknown): SubtitlePosition {
  return value === 'bottom' || value === 'lower' || value === 'middle' || value === 'top'
    ? value
    : 'auto'
}

export function normalizeSubtitleStyle(value: unknown): SubtitleStylePreset {
  return value === 'outline' || value === 'box' ? value : 'shadow'
}

export function loadSubtitlePosition(): SubtitlePosition {
  if (typeof window === 'undefined') return 'auto'
  try {
    return normalizeSubtitlePosition(window.localStorage.getItem(POSITION_KEY))
  } catch {
    return 'auto'
  }
}

export function loadSubtitleStyle(): SubtitleStylePreset {
  if (typeof window === 'undefined') return 'shadow'
  try {
    return normalizeSubtitleStyle(window.localStorage.getItem(STYLE_KEY))
  } catch {
    return 'shadow'
  }
}

export function saveSubtitlePosition(position: SubtitlePosition): void {
  try {
    window.localStorage.setItem(POSITION_KEY, position)
  } catch {
    // localStorage may be unavailable in private mode; the player still works.
  }
}

export function saveSubtitleStyle(style: SubtitleStylePreset): void {
  try {
    window.localStorage.setItem(STYLE_KEY, style)
  } catch {
    // localStorage may be unavailable in private mode; the player still works.
  }
}

export function subtitleTextStyle(style: SubtitleStylePreset): CSSProperties {
  if (style === 'outline') {
    return {
      fontWeight: 700,
      textShadow: [
        '-1.5px 0 #000',
        '1.5px 0 #000',
        '0 -1.5px #000',
        '0 1.5px #000',
        '-1px -1px #000',
        '1px -1px #000',
        '-1px 1px #000',
        '1px 1px #000',
      ].join(', '),
    }
  }
  if (style === 'box') {
    return {
      fontWeight: 600,
      background: 'rgba(0, 0, 0, 0.72)',
      padding: '0.16em 0.5em',
      borderRadius: '0.24em',
      boxDecorationBreak: 'clone',
      WebkitBoxDecorationBreak: 'clone',
      textShadow: '0 1px 2px rgba(0, 0, 0, 0.85)',
    }
  }
  return {
    fontWeight: 500,
    textShadow:
      '0 1px 3px rgba(0, 0, 0, 0.95), 0 0 8px rgba(0, 0, 0, 0.85), 0 0 16px rgba(0, 0, 0, 0.65)',
  }
}
