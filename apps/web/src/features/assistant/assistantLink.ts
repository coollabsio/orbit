import { useEffect } from 'react'
import { useLocation, useNavigate } from 'react-router'
import { openAssistant } from './useAssistantContext'

/** The conversation a link opens in the assistant (`?assistant=<id>`, as a push of an automation's notice has), and
 *  the query without it. */
export function assistantFromSearch(search: string): { conversationId: string | null; search: string } {
  const params = new URLSearchParams(search)
  const conversationId = params.get('assistant') || null
  params.delete('assistant')
  const rest = params.toString()
  return { conversationId, search: rest ? `?${rest}` : '' }
}

/** Opens the assistant on the conversation a link names, then drops the parameter so a reload does not reopen it. */
export function useAssistantLink() {
  const location = useLocation()
  const navigate = useNavigate()
  useEffect(() => {
    const { conversationId, search } = assistantFromSearch(location.search)
    if (!location.search.includes('assistant=')) return
    if (conversationId) openAssistant(conversationId)
    void navigate({ pathname: location.pathname, search, hash: location.hash }, { replace: true })
  }, [location.search, location.pathname, location.hash, navigate])
}
