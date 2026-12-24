import test from 'node:test'
import assert from 'node:assert/strict'
import {
  formatAgo,
  formatClock,
  formatDateTime,
  formatDuration,
  formatDurationMinutes,
  formatDurationSeconds,
  formatHm,
  formatMonthDayTime,
  formatRelativeDate,
  formatUntil,
  formatWhen,
  sameDay,
  toDate,
} from '../src/lib/time.ts'

test('toDate handles Unix seconds, Unix ms, ISO strings, Date, and empty inputs', () => {
  assert.equal(toDate(null), null)
  assert.equal(toDate(undefined), null)
  assert.equal(toDate(''), null)
  assert.equal(toDate(0), null)
  assert.equal(toDate('not-a-date'), null)

  const sec = 1_700_000_000
  assert.equal(toDate(sec)?.getTime(), sec * 1000)
  assert.equal(toDate(sec * 1000)?.getTime(), sec * 1000)
  assert.equal(toDate('2026-05-01T08:30:00Z')?.toISOString(), '2026-05-01T08:30:00.000Z')
})

test('formatAgo covers empty, just now, minutes, hours, days, and future mode', () => {
  const now = new Date(2026, 4, 10, 12, 0, 0)
  const nowSec = Math.floor(now.getTime() / 1000)

  assert.equal(formatAgo(null), '')
  assert.equal(formatAgo(null, { empty: '从未' }), '从未')
  assert.equal(formatAgo(nowSec - 30, { now }), '刚刚')
  assert.equal(formatAgo(nowSec - 300, { now }), '5 分钟前')
  assert.equal(formatAgo(nowSec - 7200, { now }), '2 小时前')
  assert.equal(formatAgo(nowSec - 3 * 86400, { now }), '3 天前')
  assert.equal(formatAgo(nowSec + 600, { now, allowFuture: true }), '10 分钟后')
})

test('formatWhen distinguishes today, yesterday, and older dates', () => {
  const now = new Date(2026, 4, 10, 14, 5, 0)
  const today = new Date(2026, 4, 10, 9, 3, 0)
  const yesterday = new Date(2026, 4, 9, 21, 15, 0)
  const older = new Date(2026, 3, 2, 7, 8, 0)

  assert.equal(sameDay(today, now), true)
  assert.equal(sameDay(yesterday, now), false)
  assert.equal(formatWhen(today, now), '今天 09:03')
  assert.equal(formatWhen(yesterday, now), '昨天 21:15')
  assert.equal(formatWhen(older, now), '04-02 07:08')
  assert.equal(formatWhen(null, now, '从未'), '从未')
})

test('formatUntil and duration/clock/date formatters produce deterministic outputs', () => {
  const now = new Date(2026, 4, 10, 12, 0, 0)
  const nowMs = now.getTime()

  assert.equal(formatUntil(nowMs - 1000, now), '到点了')
  assert.equal(formatUntil(nowMs + 15 * 60_000, now), '15 分钟后')
  assert.equal(formatUntil(nowMs + 3 * 3600_000, now), '3 小时后')
  assert.equal(formatUntil(nowMs + 2 * 86400_000, now), '2 天后')

  assert.equal(formatDuration(nowMs, nowMs + 42_000), '42 秒')
  assert.equal(formatDuration(nowMs, nowMs + 12 * 60_000), '12 分钟')
  assert.equal(formatDuration(nowMs, nowMs + 5400_000), '1.5 小时')

  assert.equal(formatDurationSeconds(1800), '30 分钟')
  assert.equal(formatDurationSeconds(5400), '1.5 小时')

  assert.equal(formatDurationMinutes(45), '45 分钟')
  assert.equal(formatDurationMinutes(180), '3 小时')
  assert.equal(formatDurationMinutes(4320), '3 天')

  assert.equal(formatClock(0), '0:00')
  assert.equal(formatClock(65), '1:05')
  assert.equal(formatClock(1205), '20:05')

  assert.equal(formatHm(new Date(2026, 4, 10, 8, 7)), '08:07')
  assert.equal(formatMonthDayTime(new Date(2026, 4, 10, 8, 7)), '05-10 08:07')
  assert.equal(formatDateTime(new Date(2026, 4, 10, 8, 7).toISOString()), '2026/05/10 08:07')
  assert.equal(formatDateTime(null, Math.floor(new Date(2026, 4, 10, 8, 7).getTime() / 1000)), '2026/05/10 08:07')

  assert.equal(formatRelativeDate(new Date(2026, 4, 10, 6, 0), now), '今天')
  assert.equal(formatRelativeDate(new Date(2026, 4, 9, 6, 0), now), '昨天')
  assert.equal(formatRelativeDate(new Date(2026, 4, 5, 6, 0), now), '5天前')
  assert.equal(formatRelativeDate(new Date(2026, 3, 1, 6, 0), now), '4月1日')
})
