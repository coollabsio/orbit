/**
 * A ring notification that was answered opens its chat page with `?call=<id>&answer=1`: the call to join and its
 * conversation, or null for any other page.
 */
export function callToAnswer(pathname: string, search: string): { callId: string; conversationId: string } | null {
  const params = new URLSearchParams(search)
  const callId = params.get('call')
  const conversationId = /\/chat\/([^/]+)/.exec(pathname)?.[1]
  if (!callId || params.get('answer') !== '1' || !conversationId) return null
  return { callId, conversationId: decodeURIComponent(conversationId) }
}

/** The search without the answer parameters, so a reload does not answer again. */
export function withoutCallLink(search: string): string {
  const params = new URLSearchParams(search)
  params.delete('call')
  params.delete('answer')
  const rest = params.toString()
  return rest ? `?${rest}` : ''
}
