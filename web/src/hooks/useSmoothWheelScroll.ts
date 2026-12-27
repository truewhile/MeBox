import { useEffect, useRef, type RefObject } from 'react'

/**
 * 滚轮平滑滚动：把离散的滚轮格数累加成一个「目标位置」，
 * 再让 scrollTop 每帧向它逼近，于是滚动像手机上下滑动一样连续、带减速惯性，
 * 而不是浏览器的整格跳变。
 *
 * 参考帧间隔（60Hz）下的逼近比例：越大越跟手，越小越飘。
 */
const EASE_PER_FRAME = 0.2
/** 每帧的基准毫秒数。按真实帧间隔换算，120Hz 屏上速度才不会翻倍。 */
const FRAME_MS = 1000 / 60
/** 与目标相差小于这个像素直接落位，省掉最后一帧帧逼近。 */
const EPSILON = 0.5
/** 单帧最大推进间隔，避免切标签页回来后一步跳很远。 */
const MAX_FRAME_MS = 64

/**
 * 给一个纵向滚动容器接上「类手机滑动」的滚轮滚动。
 *
 * - 只用滚轮事件驱动，触摸/拖动滚动条时立刻交还控制权，不和手指打架。
 * - `ctrl/cmd + 滚轮`（浏览器缩放）不接管。
 * - 容器不可滚动且没有 `onReachEnd` 时不做 `preventDefault`。
 *
 * @param ref 滚动容器（`overflow-y: auto`）。
 * @param enabled 是否接管；翻页模式等由别处处理滚轮的场景传 `false`。
 * @param onReachEnd 已经滚到章末后仍继续向下滚时触发（一次手势只触发一次），
 *   由宿主切到下一章；不传则滚到边界后停住。
 * @param onReachStart 已经滚到章首后仍继续向上滚时触发（一次手势只触发一次），
 *   由宿主切到上一章；不传则滚到边界后停住。
 */
export function useSmoothWheelScroll(
  ref: RefObject<HTMLElement>,
  enabled: boolean,
  onReachEnd?: () => void,
  onReachStart?: () => void,
): void {
  const targetRef = useRef<number | null>(null)
  const rafRef = useRef<number | null>(null)
  const lastFrameRef = useRef(0)
  // 章界锁与手势时间放在 ref 里：切章会让回调变成新函数，
  // 若跟着 effect 重建，同一次滚动手势的剩余惯性就会漏进新章。
  const edgeLockRef = useRef<'start' | 'end' | null>(null)
  const lastWheelAtRef = useRef(0)
  const onReachEndRef = useRef(onReachEnd)
  const onReachStartRef = useRef(onReachStart)
  useEffect(() => {
    onReachEndRef.current = onReachEnd
  }, [onReachEnd])
  useEffect(() => {
    onReachStartRef.current = onReachStart
  }, [onReachStart])

  useEffect(() => {
    const el = ref.current
    if (!el || !enabled) return
    edgeLockRef.current = null
    lastWheelAtRef.current = 0

    const stop = () => {
      if (rafRef.current !== null) {
        cancelAnimationFrame(rafRef.current)
        rafRef.current = null
      }
      targetRef.current = null
      lastFrameRef.current = 0
    }

    const step = (now: number) => {
      rafRef.current = null
      const target = targetRef.current
      const node = ref.current
      if (target === null || !node) return

      const dt = lastFrameRef.current === 0 ? FRAME_MS : Math.min(MAX_FRAME_MS, now - lastFrameRef.current)
      lastFrameRef.current = now

      const diff = target - node.scrollTop
      if (Math.abs(diff) < EPSILON) {
        node.scrollTop = target
        targetRef.current = null
        lastFrameRef.current = 0
        return
      }

      const before = node.scrollTop
      node.scrollTop = before + diff * (1 - Math.pow(1 - EASE_PER_FRAME, dt / FRAME_MS))
      // 到了滚动边界（或内容变短被浏览器夹住）时 scrollTop 不动了，
      // 再继续逼近就是 rAF 空转，直接收手。
      if (node.scrollTop === before) {
        targetRef.current = null
        lastFrameRef.current = 0
        return
      }
      rafRef.current = requestAnimationFrame(step)
    }

    const onWheel = (e: WheelEvent) => {
      // ctrl/cmd+滚轮是浏览器缩放，别抢
      if (e.ctrlKey || e.metaKey || e.deltaY === 0) return
      const reachEnd = onReachEndRef.current
      const reachStart = onReachStartRef.current
      const max = Math.max(0, el.scrollHeight - el.clientHeight)
      if (max <= 0 && !reachEnd && !reachStart) return
      e.preventDefault()
      // deltaMode: 0=像素 1=行 2=页，统一折算成像素
      const unit = e.deltaMode === 1 ? 16 : e.deltaMode === 2 ? el.clientHeight : 1
      const now = Date.now()
      // 一次连续滚动手势里，滚到章末/章首之后继续同方向滚才算「要下一章/上一章」。
      if (now - lastWheelAtRef.current > 300) edgeLockRef.current = null
      lastWheelAtRef.current = now
      if (e.deltaY > 0 && edgeLockRef.current === 'start') edgeLockRef.current = null
      if (e.deltaY < 0 && edgeLockRef.current === 'end') edgeLockRef.current = null
      // 同一次连续滚动已经触发过切章：剩下的滚轮惯性/连滚全部吞掉，
      // 等手势停下（间隔超过 300ms）再让新章正常响应，避免新章一进来被滑走一屏。
      if (edgeLockRef.current) return
      const base = targetRef.current ?? el.scrollTop
      // 章界处的 scrollTop 可能是小数/被整数 scrollHeight 向上取整；判定留余量，
      // 和 goNext / goPrev 的章界判定一致。
      if (reachEnd && e.deltaY > 0 && base + el.clientHeight >= el.scrollHeight - 2) {
        edgeLockRef.current = 'end'
        stop()
        reachEnd()
        return
      }
      if (reachStart && e.deltaY < 0 && base <= 1) {
        edgeLockRef.current = 'start'
        stop()
        reachStart()
        return
      }
      targetRef.current = Math.min(max, Math.max(0, base + e.deltaY * unit))
      if (rafRef.current === null) {
        lastFrameRef.current = 0
        rafRef.current = requestAnimationFrame(step)
      }
    }

    // 手指按下（移动端滑动、拖滚动条、点分区）立刻停掉动画，把控制权交还用户
    const onTakeover = () => stop()

    el.addEventListener('wheel', onWheel, { passive: false })
    el.addEventListener('pointerdown', onTakeover)
    el.addEventListener('touchstart', onTakeover, { passive: true })
    return () => {
      el.removeEventListener('wheel', onWheel)
      el.removeEventListener('pointerdown', onTakeover)
      el.removeEventListener('touchstart', onTakeover)
      stop()
    }
  }, [ref, enabled])
}
