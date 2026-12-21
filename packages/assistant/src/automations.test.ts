import { expect, test } from 'bun:test'
import { automationNotice, automationState, clockTime, defaultPlan, runAt, runStatusText, scheduleCron, schedulePlan, type SchedulePlan } from './automations'

test('each picker choice makes its cron', () => {
  const plan = (over: Partial<SchedulePlan>): SchedulePlan => ({ ...defaultPlan(), ...over })
  expect(scheduleCron(plan({ kind: 'hourly', minute: 15 }))).toBe('15 * * * *')
  expect(scheduleCron(plan({ kind: 'daily', time: '07:30' }))).toBe('30 7 * * *')
  expect(scheduleCron(plan({ kind: 'weekdays', time: '09:00' }))).toBe('0 9 * * 1-5')
  expect(scheduleCron(plan({ kind: 'weekly', time: '17:05', days: [4, 1] }))).toBe('5 17 * * 1,4')
  expect(scheduleCron(plan({ kind: 'monthly', time: '08:00', dayOfMonth: 22 }))).toBe('0 8 22 * *')
  expect(scheduleCron(plan({ kind: 'custom', cron: '  0 9  1-7 * 1 ' }))).toBe('0 9 1-7 * 1')
})

test('a weekly plan with no day is not a schedule yet', () => {
  expect(scheduleCron({ ...defaultPlan(), kind: 'weekly', days: [] })).toBe('')
})

test('a saved cron reopens in the picker when it has a picker shape', () => {
  expect(schedulePlan('15 * * * *')).toMatchObject({ kind: 'hourly', minute: 15 })
  expect(schedulePlan('30 7 * * *')).toMatchObject({ kind: 'daily', time: '07:30' })
  expect(schedulePlan('0 9 * * MON-FRI')).toMatchObject({ kind: 'weekdays', time: '09:00' })
  expect(schedulePlan('0 9 * * 1,2,3,4,5')).toMatchObject({ kind: 'weekdays' })
  expect(schedulePlan('0 9 * * mon,thu')).toMatchObject({ kind: 'weekly', days: [1, 4] })
  expect(schedulePlan('0 9 * * 7')).toMatchObject({ kind: 'weekly', days: [0] })
  expect(schedulePlan('0 8 22 * *')).toMatchObject({ kind: 'monthly', dayOfMonth: 22, time: '08:00' })
  expect(schedulePlan('0 9 1-7 * 1')).toMatchObject({ kind: 'custom', cron: '0 9 1-7 * 1' })
  expect(schedulePlan('0 9,17 * * *')).toMatchObject({ kind: 'custom' })
})

test('an automation notice reads as its owner expects', () => {
  const base = { assistant_title: 'Weekly summary', assistant_detail: 'You finished 4 tasks.' }
  expect(automationNotice({ ...base, assistant_notice: 'answered' })).toEqual({ title: 'Weekly summary', body: 'You finished 4 tasks.' })
  expect(automationNotice({ ...base, assistant_notice: 'approval', assistant_detail: 'Waiting for your approval to send mail.' }))
    .toEqual({ title: 'Weekly summary needs your approval', body: 'Waiting for your approval to send mail.' })
  expect(automationNotice({ ...base, assistant_notice: 'question', assistant_detail: null }))
    .toEqual({ title: 'Weekly summary has a question', body: 'Open it to answer.' })
  expect(automationNotice({ ...base, assistant_notice: 'turned_off', assistant_detail: 'The AI key was refused.' }))
    .toEqual({ title: 'Weekly summary was turned off', body: 'The AI key was refused.' })
  expect(automationNotice({ assistant_title: null, assistant_notice: 'answered', assistant_detail: null }))
    .toEqual({ title: 'An automation', body: 'Open it to read the answer.' })
})

test('a run time reads in the automation’s own zone', () => {
  const monday9Berlin = Date.UTC(2026, 11, 21, 8, 0)
  expect(runAt(monday9Berlin, 'Europe/Berlin', 'en-GB')).toBe('Mon 21 Dec, 09:00')
  expect(runAt(monday9Berlin, 'America/New_York', 'en-GB')).toBe('Mon 21 Dec, 03:00')
  expect(runAt(monday9Berlin, 'Not/AZone', 'en-GB')).toMatch(/21 Dec/)
})

test('an automation says when it runs next, or why it does not', () => {
  const at = Date.UTC(2026, 11, 21, 8, 0)
  expect(automationState({ enabled: true, next_run_at: at, timezone: 'Europe/Berlin', failures: 0 })).toBe(`Next run ${runAt(at, 'Europe/Berlin')}`)
  expect(automationState({ enabled: false, next_run_at: null, timezone: 'UTC', failures: 3 })).toBe('Turned off after 3 failed runs')
  expect(automationState({ enabled: false, next_run_at: null, timezone: 'UTC', failures: 1 })).toBe('Paused')
})

test('a run status reads as words', () => {
  expect(runStatusText.awaiting_approval).toBe('Waiting for your approval')
  expect(runStatusText.cancelled).toBe('Stopped')
})

test('a typed time reads as a clock time, or as nothing', () => {
  expect(clockTime('9:05')).toBe('09:05')
  expect(clockTime(' 17.30 ')).toBe('17:30')
  expect(clockTime('23:59')).toBe('23:59')
  expect(clockTime('24:00')).toBeNull()
  expect(clockTime('9:60')).toBeNull()
  expect(clockTime('9')).toBeNull()
  expect(clockTime('')).toBeNull()
})
