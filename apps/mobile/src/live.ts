import type { ChatEvent } from '@orbit/api/generated/types.gen'
import { useQueryClient } from '@tanstack/react-query'
import { useEffect } from 'react'
import { AppState, Platform } from 'react-native'

import { keys, mailKeys } from './data/keys'
import { mailEventKeys } from './data/mail'
import { callWire, chatResyncKeys, githubPullKeys, LiveCursor, parseLiveFrame, parseWorkspaceEvent, socketUrl, workspaceEventKeys } from './data/live'
import { callStore } from './calls/store'
import { reconnectingSocket, type SocketLike } from './data/socket'
import { applyChatEvents } from './chat-cache'
import { readPresenceFrame, resetPresence } from './data/chat-presence'
import { useOrbit } from './orbit-context'
import { sessionHeaders } from './data/accounts'


/** React Native's `WebSocket` takes the upgrade headers as a third argument. The DOM typings in scope do not know it. */
const NativeWebSocket = WebSocket as unknown as new (url: string, protocols: null, options: { headers: Record<string, string> }) => SocketLike

const isChatEvent = (value: unknown): value is ChatEvent => typeof value === 'object' && value !== null && typeof (value as { type?: unknown }).type === 'string'

/**
 * Keeps the workspace's queries fresh while the app is open: the workspace events socket marks task, project and inbox
 * queries stale, and the live socket patches chat in place and marks mail stale on its `mail` events. Both send the session as a bearer token in the upgrade.
 * In the background both close; back in the foreground they connect at once and resume where they stopped.
 */
export function useLiveUpdates() {
  const { session, workspaceId } = useOrbit()
  const queryClient = useQueryClient()

  useEffect(() => {
    // A browser WebSocket cannot send the bearer header, so the web preview runs without live updates.
    if (Platform.OS === 'web') return
    const { server } = session
    const headers = sessionHeaders(session)
    const create = (url: string) => new NativeWebSocket(url, null, { headers })
    const invalidate = (queryKeys: readonly (readonly string[])[]) => {
      for (const queryKey of queryKeys) void queryClient.invalidateQueries({ queryKey })
    }
    // A closed session: the next request gets the 401 that signs out.
    const ended = () => invalidate([keys.workspaces])

    let after: string | undefined
    const events = reconnectingSocket({
      url: () => socketUrl(server, `/api/v1/workspaces/${workspaceId}/events`, { after }),
      create,
      onEnded: ended,
      onMessage: (raw) => {
        const event = parseWorkspaceEvent(raw)
        if (!event) return
        after = event.sequence
        invalidate(workspaceEventKeys(event, workspaceId))
        // best effort: GitHub may refuse (no connection, an outage); the workspace refresh never waits for it
        for (const queryKey of githubPullKeys(event, workspaceId)) void queryClient.invalidateQueries({ queryKey, exact: true }).catch(() => {})
      },
    })

    const cursor = new LiveCursor()
    const live = reconnectingSocket({
      url: () => socketUrl(server, `/api/v1/workspaces/${workspaceId}/live`, cursor.query()),
      create,
      onEnded: ended,
      silenceMs: 45_000,
      onMessage: (raw) => {
        // who is online: the first `hello` frame lists everyone, `presence` events change one person
        readPresenceFrame(raw)
        const frame = parseLiveFrame(raw)
        if (!frame) return
        cursor.read(frame)
        // A new connection: the open calls are read again, and a call reads the signals it missed.
        if (frame.type === 'hello') {
          void callStore.refresh()
          callStore.handleReconnect()
        }
        if (frame.type === 'resync') {
          invalidate(chatResyncKeys(workspaceId))
          void queryClient.invalidateQueries({ queryKey: mailKeys.all(workspaceId) })
        }
        // mail has its own topic, as on the web: the changed thread, the lists, the counts and the send views
        if (frame.type === 'event' && frame.topic === 'mail') {
          for (const queryKey of mailEventKeys(frame.event, workspaceId)) void queryClient.invalidateQueries({ queryKey })
        }
        const call = callWire(frame)
        if (call) callStore.handleWire(workspaceId, call)
        else if (frame.type === 'event' && frame.topic === 'chat' && isChatEvent(frame.event)) {
          applyChatEvents(queryClient, workspaceId, [frame.event])
        }
      },
    })

    const appState = AppState.addEventListener('change', (next) => {
      if (next === 'active') {
        events.reconnect()
        live.reconnect()
      } else if (next === 'background') {
        events.close()
        // In a call the app keeps running (background audio): its signals still need the live socket.
        if (!callStore.get().active) live.close()
      }
    })
    return () => {
      appState.remove()
      events.close()
      live.close()
      resetPresence()
    }
  }, [queryClient, session, workspaceId])
}
