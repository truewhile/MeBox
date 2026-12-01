import {
  formatSubtitleDelay,
  normalizeSubtitleDelay,
  SUBTITLE_DELAY_LIMIT,
  subtitleTrackDelayKey,
} from './subtitleDisplay.ts'

function check(name: string, condition: boolean) {
  if (!condition) throw new Error(`subtitleDisplay: ${name}`)
}

check('missing value means no delay', normalizeSubtitleDelay(undefined) === 0)
check('non numeric value means no delay', normalizeSubtitleDelay('abc') === 0)
check('numeric strings are accepted', normalizeSubtitleDelay('0.5') === 0.5)
check('negative delay is kept', normalizeSubtitleDelay(-2) === -2)
check('value snaps to 0.1 second steps', normalizeSubtitleDelay(0.14) === 0.1)
check('value snaps up to 0.1 second steps', normalizeSubtitleDelay(0.16) === 0.2)
check(
  'value above the limit is clamped',
  normalizeSubtitleDelay(SUBTITLE_DELAY_LIMIT + 5) === SUBTITLE_DELAY_LIMIT,
)
check(
  'value below the limit is clamped',
  normalizeSubtitleDelay(-SUBTITLE_DELAY_LIMIT - 5) === -SUBTITLE_DELAY_LIMIT,
)
check(
  'repeated 0.1 steps do not drift',
  normalizeSubtitleDelay(normalizeSubtitleDelay(0.1) + normalizeSubtitleDelay(0.2)) === 0.3,
)
check('zero delay formatting', formatSubtitleDelay(0) === '0.0 秒')
check('positive delay formatting keeps a plus sign', formatSubtitleDelay(0.5) === '+0.5 秒')
check('negative delay formatting keeps a minus sign', formatSubtitleDelay(-1) === '-1.0 秒')
check('delay formatting rounds to one decimal', formatSubtitleDelay(2.34) === '+2.3 秒')

check(
  'same track path under different media gets its own key',
  subtitleTrackDelayKey('media-a', 'embedded:1') !== subtitleTrackDelayKey('media-b', 'embedded:1'),
)

console.log('subtitleDisplay.test.ts ok')
