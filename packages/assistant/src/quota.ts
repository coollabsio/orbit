/** The member's or the workspace's assistant runs this month, as `GET …/assistant/status` reports them. */
export type Quota = { used: number; limit: number; scope: 'user' | 'workspace'; resets_at: number }

const monthName = (at: Date) => at.toLocaleString('en-US', { month: 'long', timeZone: 'UTC' })

/**
 * The panel's quiet notice from 80 % of the limit: how many messages are used and when they reset. At the limit it
 * is the sentence the server refuses a message with.
 */
export function quotaNotice(quota: Quota | null | undefined): string | null {
  if (!quota || quota.used < quota.limit * 0.8) return null
  const resets = new Date(quota.resets_at)
  const month = new Date(Date.UTC(resets.getUTCFullYear(), resets.getUTCMonth() - 1, 1))
  const tail = `for ${monthName(month)}. Resets on ${monthName(resets)} 1.`
  const messages = quota.limit === 1 ? '1 assistant message' : `${quota.limit} assistant messages`
  const user = quota.scope === 'user'
  if (quota.limit === 0) return user ? `You have no assistant messages ${tail}` : `This workspace has no assistant messages ${tail}`
  if (quota.used >= quota.limit) return user ? `You used your ${messages} ${tail}` : `This workspace used its ${messages} ${tail}`
  return user ? `You used ${quota.used} of your ${messages} ${tail}` : `This workspace used ${quota.used} of its ${messages} ${tail}`
}

/** "1 message", "12 messages". */
export const messageCount = (n: number) => (n === 1 ? '1 message' : `${n} messages`)

const compact = new Intl.NumberFormat('en-US', { notation: 'compact', maximumFractionDigits: 1 })

/** One member's month: "2 messages, 1.5K tokens". */
export const usageLine = (runs: number, tokens: number) => `${messageCount(runs)}, ${compact.format(tokens)} tokens`

/** The instance-model limits of a workspace in one sentence. */
export function limitsText(user: number | null, workspace: number | null): string {
  if (user === null && workspace === null) return 'No monthly limits.'
  const parts = [user !== null ? `${messageCount(user)} per member` : null, workspace !== null ? `${user !== null ? workspace : messageCount(workspace)} for the workspace` : null]
  return `Limits on the instance model: ${parts.filter(Boolean).join(' and ')} each month.`
}
