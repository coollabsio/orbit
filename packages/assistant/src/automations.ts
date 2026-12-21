// Automations (spec §8): the schedule picker of the automation form, as a five-field cron the server reads in the
// automation's time zone, and the inbox copy of an automation's notices. Shared by web and mobile.

/** How often an automation runs; `custom` is any other cron. */
export type ScheduleKind = 'hourly' | 'daily' | 'weekdays' | 'weekly' | 'monthly' | 'custom'

export const scheduleKinds: { kind: ScheduleKind; label: string }[] = [
  { kind: 'hourly', label: 'Every hour' },
  { kind: 'daily', label: 'Every day' },
  { kind: 'weekdays', label: 'Weekdays' },
  { kind: 'weekly', label: 'Weekly' },
  { kind: 'monthly', label: 'Monthly' },
  { kind: 'custom', label: 'Custom' },
]

/** The days of the week, from Sunday (0), as the picker shows them. */
export const weekdayLabels = ['Sun', 'Mon', 'Tue', 'Wed', 'Thu', 'Fri', 'Sat']

export interface SchedulePlan {
  kind: ScheduleKind
  /** `HH:MM`, for every kind but hourly and custom. */
  time: string
  /** The minute past each hour, for hourly. */
  minute: number
  /** Days of the week (0 Sunday), for weekly. */
  days: number[]
  /** For monthly. */
  dayOfMonth: number
  /** For custom. */
  cron: string
}

/** Mondays at 9:00: what a new automation starts with. */
export function defaultPlan(): SchedulePlan {
  return { kind: 'weekly', time: '09:00', minute: 0, days: [1], dayOfMonth: 1, cron: '' }
}

function hourMinute(time: string): [number, number] {
  const [hour, minute] = time.split(':').map(Number)
  return [hour ?? 0, minute ?? 0]
}

/** The plan as a cron; empty while it is not a schedule yet (a week with no day). */
export function scheduleCron(plan: SchedulePlan): string {
  const [hour, minute] = hourMinute(plan.time)
  switch (plan.kind) {
    case 'hourly':
      return `${plan.minute} * * * *`
    case 'daily':
      return `${minute} ${hour} * * *`
    case 'weekdays':
      return `${minute} ${hour} * * 1-5`
    case 'weekly': {
      const days = [...new Set(plan.days)].sort((a, b) => a - b)
      return days.length ? `${minute} ${hour} * * ${days.join(',')}` : ''
    }
    case 'monthly':
      return `${minute} ${hour} ${plan.dayOfMonth} * *`
    case 'custom':
      return plan.cron.trim().split(/\s+/).join(' ')
  }
}

const dayNames: Record<string, number> = { sun: 0, mon: 1, tue: 2, wed: 3, thu: 4, fri: 5, sat: 6 }

/** The days of a day-of-week field that lists single days or one range; null for anything else. */
function weekdays(field: string): number[] | null {
  const day = (text: string): number | null => {
    const value = text in dayNames ? dayNames[text] : /^\d$/.test(text) ? Number(text) : NaN
    return value >= 0 && value <= 7 ? value % 7 : null
  }
  const out = new Set<number>()
  for (const item of field.toLowerCase().split(',')) {
    const [from, to] = item.split('-')
    const a = day(from ?? '')
    const b = to === undefined ? a : day(to)
    if (a === null || b === null || b < a) return null
    for (let d = a; d <= b; d++) out.add(d)
  }
  return [...out].sort((x, y) => x - y)
}

const pad = (n: number) => String(n).padStart(2, '0')

/** A saved cron in the picker: its own kind when it has one of the picker's shapes, else custom. */
export function schedulePlan(cron: string): SchedulePlan {
  const plan = { ...defaultPlan(), cron: cron.trim().split(/\s+/).join(' ') }
  const custom = { ...plan, kind: 'custom' as const }
  const fields = plan.cron.split(' ')
  if (fields.length !== 5) return custom
  const [minuteField, hourField, dayField, monthField, dowField] = fields as [string, string, string, string, string]
  const number = (text: string, max: number) => (/^\d{1,2}$/.test(text) && Number(text) <= max ? Number(text) : null)
  const minute = number(minuteField, 59)
  if (minute === null || monthField !== '*') return custom
  if (hourField === '*') return dayField === '*' && dowField === '*' ? { ...plan, kind: 'hourly', minute } : custom
  const hour = number(hourField, 23)
  if (hour === null) return custom
  const time = `${pad(hour)}:${pad(minute)}`
  if (dayField === '*' && dowField === '*') return { ...plan, kind: 'daily', time }
  if (dayField === '*') {
    const days = weekdays(dowField)
    if (!days) return custom
    if (days.join(',') === '1,2,3,4,5') return { ...plan, kind: 'weekdays', time }
    return { ...plan, kind: 'weekly', time, days }
  }
  const day = number(dayField, 31)
  if (dowField === '*' && day !== null && day >= 1) return { ...plan, kind: 'monthly', time, dayOfMonth: day }
  return custom
}

const weekdayNames = ['Sundays', 'Mondays', 'Tuesdays', 'Wednesdays', 'Thursdays', 'Fridays', 'Saturdays']

function joinWords(words: string[]): string {
  return words.length < 2 ? (words[0] ?? '') : `${words.slice(0, -1).join(', ')} and ${words.at(-1)}`
}

function ordinal(n: number): string {
  const tens = n % 100
  const suffix = tens >= 11 && tens <= 13 ? 'th' : (['th', 'st', 'nd', 'rd'][n % 10] ?? 'th')
  return `${n}${suffix}`
}

/**
 * A cron in words for the picker's shapes ("Fridays at 16:00"), as the server's schedule text says it without the
 * time zone; null for any other cron.
 */
export function scheduleWords(cron: string): string | null {
  const plan = schedulePlan(cron)
  const [hour, minute] = hourMinute(plan.time)
  const at = `${hour}:${pad(minute)}`
  switch (plan.kind) {
    case 'hourly':
      return `Every hour at :${pad(plan.minute)}`
    case 'daily':
      return `Every day at ${at}`
    case 'weekdays':
      return `Weekdays at ${at}`
    case 'weekly':
      return `${joinWords(plan.days.map((d) => weekdayNames[d] ?? ''))} at ${at}`
    case 'monthly':
      return `Monthly on the ${ordinal(plan.dayOfMonth)} at ${at}`
    case 'custom':
      return null
  }
}

/** The fields of an automation's inbox notice (notification kind `assistant`). */
export interface AutomationNoticeFields {
  assistant_notice?: string | null
  assistant_title?: string | null
  assistant_detail?: string | null
}

/** What an automation's notice says, as the push of the same notice does. */
export function automationNotice(n: AutomationNoticeFields): { title: string; body: string } {
  const name = n.assistant_title || 'An automation'
  const detail = n.assistant_detail ?? ''
  switch (n.assistant_notice) {
    case 'approval':
      return { title: `${name} needs your approval`, body: detail || 'Open it to approve or deny.' }
    case 'question':
      return { title: `${name} has a question`, body: detail || 'Open it to answer.' }
    case 'turned_off':
      return { title: `${name} was turned off`, body: detail || 'It failed three times in a row.' }
    default:
      return { title: name, body: detail || 'Open it to read the answer.' }
  }
}

/** A run's time in the automation's own zone, as "Mon 21 Dec, 09:00" reads in the locale. */
export function runAt(ms: number, timeZone: string, locale?: string): string {
  const options: Intl.DateTimeFormatOptions = { weekday: 'short', day: 'numeric', month: 'short', hour: '2-digit', minute: '2-digit', hourCycle: 'h23' }
  try {
    return new Intl.DateTimeFormat(locale, { ...options, timeZone }).format(ms)
  } catch {
    return new Intl.DateTimeFormat(locale, options).format(ms)
  }
}

/** When an automation runs next, or why it does not. */
export function automationState(automation: { enabled: boolean; next_run_at: number | null; timezone: string; failures: number }): string {
  if (automation.enabled && automation.next_run_at) return `Next run ${runAt(automation.next_run_at, automation.timezone)}`
  if (automation.failures >= 3) return 'Turned off after 3 failed runs'
  return 'Paused'
}

/** A run's status as the member reads it in an automation's past runs. */
export const runStatusText = {
  running: 'Running',
  awaiting_approval: 'Waiting for your approval',
  awaiting_input: 'Waiting for your answer',
  done: 'Done',
  failed: 'Failed',
  interrupted: 'Interrupted',
  cancelled: 'Stopped',
} as const satisfies Record<string, string>

/** A time typed on a phone ("9:05", "17.30") as the picker's "HH:MM"; null when it is not a time of day. */
export function clockTime(text: string): string | null {
  const match = /^\s*(\d{1,2})[:.](\d{2})\s*$/.exec(text)
  if (!match) return null
  const hour = Number(match[1])
  const minute = Number(match[2])
  if (hour > 23 || minute > 59) return null
  return `${String(hour).padStart(2, '0')}:${match[2]}`
}
