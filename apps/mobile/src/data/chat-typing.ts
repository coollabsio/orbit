/**
 * Who is typing in a conversation or a thread, from the live socket's `typing` signals, as the web keeps it
 * (`features/chat/api/liveStore.ts`): a typist is forgotten 10 seconds after their last signal, or at once when their
 * message arrives. Orbit types too while an `@Orbit` run works. Signals are never fetched, so they stay out of the query
 * cache.
 */
import { useSyncExternalStore } from 'react'

/** The id Orbit's typing signals carry (the server's `chat.AssistantSenderID`). */
export const ORBIT_SENDER_ID = '00000000-0000-7000-8000-00000000a551'

const NOBODY: readonly string[] = []
const keyOf = (conversationId: string, threadRootId: string | null) => `${conversationId}:${threadRootId ?? ''}`

export interface TypingStore {
  note(conversationId: string, threadRootId: string | null, userId: string): void
  clear(conversationId: string, threadRootId: string | null, userId: string): void
  reset(): void
  /** The same array until the typists change, so `useSyncExternalStore` renders only then. */
  get(conversationId: string, threadRootId: string | null): readonly string[]
  subscribe(listener: () => void): () => void
}

export function createTypingStore(ttlMs: number): TypingStore {
  const listeners = new Set<() => void>()
  const timers = new Map<string, Map<string, ReturnType<typeof setTimeout>>>()
  const snapshots = new Map<string, readonly string[]>()

  const changed = (key: string) => {
    const users = timers.get(key)
    if (users && users.size > 0) snapshots.set(key, [...users.keys()])
    else {
      timers.delete(key)
      snapshots.delete(key)
    }
    for (const listener of listeners) listener()
  }

  const store: TypingStore = {
    note(conversationId, threadRootId, userId) {
      const key = keyOf(conversationId, threadRootId)
      const users = timers.get(key) ?? new Map<string, ReturnType<typeof setTimeout>>()
      timers.set(key, users)
      const known = users.has(userId)
      clearTimeout(users.get(userId))
      users.set(userId, setTimeout(() => store.clear(conversationId, threadRootId, userId), ttlMs))
      if (!known) changed(key)
    },
    clear(conversationId, threadRootId, userId) {
      const key = keyOf(conversationId, threadRootId)
      const users = timers.get(key)
      if (!users?.has(userId)) return
      clearTimeout(users.get(userId))
      users.delete(userId)
      changed(key)
    },
    reset() {
      for (const users of timers.values()) for (const timer of users.values()) clearTimeout(timer)
      timers.clear()
      snapshots.clear()
      for (const listener of listeners) listener()
    },
    get: (conversationId, threadRootId) => snapshots.get(keyOf(conversationId, threadRootId)) ?? NOBODY,
    subscribe(listener) {
      listeners.add(listener)
      return () => listeners.delete(listener)
    },
  }
  return store
}

/** The app's typists: one store, reset when the live socket closes. */
export const typing = createTypingStore(10_000)

/** Ids of who types in a conversation's composer (`threadRootId` null) or in one of its threads. */
export function useTyping(conversationId: string, threadRootId: string | null): readonly string[] {
  return useSyncExternalStore(typing.subscribe, () => typing.get(conversationId, threadRootId))
}

/** The names of who types, without the reader: Orbit by its name, someone the reader does not know as Someone. */
export function typingNames(ids: readonly string[], currentUserId: string | null, nameOf: (id: string) => string | undefined): string[] {
  return ids.filter((id) => id !== currentUserId).map((id) => (id === ORBIT_SENDER_ID ? 'Orbit' : (nameOf(id) ?? 'Someone')))
}

/** "Ada is typing", "Ada and Grace are typing", then "Several people are typing". Empty when nobody types. */
export function typingLabel(names: readonly string[]): string {
  if (names.length === 0) return ''
  if (names.length === 1) return `${names[0]} is typing`
  if (names.length === 2) return `${names[0]} and ${names[1]} are typing`
  return 'Several people are typing'
}

const text = (value: unknown): string | null => (typeof value === 'string' && value !== '' ? value : null)

/**
 * A `chat` event of the live socket: a `typing` signal of someone else adds them; a new message takes its author off,
 * and Orbit too when it is Orbit's answer (posted as the member who asked).
 */
export function readTypingEvent(store: TypingStore, event: unknown, currentUserId: string) {
  if (event === null || typeof event !== 'object') return
  const value = event as { type?: unknown; conversation_id?: unknown; thread_root_id?: unknown; user_id?: unknown; message?: unknown }
  if (value.type === 'typing') {
    const conversationId = text(value.conversation_id)
    const userId = text(value.user_id)
    if (conversationId && userId && userId !== currentUserId) store.note(conversationId, text(value.thread_root_id), userId)
  } else if (value.type === 'message.created' && value.message && typeof value.message === 'object') {
    const message = value.message as { conversation_id?: unknown; thread_root_id?: unknown; author_id?: unknown; bot?: { kind?: unknown } | null }
    const conversationId = text(message.conversation_id)
    if (!conversationId) return
    const threadRootId = text(message.thread_root_id)
    const authorId = text(message.author_id)
    if (authorId) store.clear(conversationId, threadRootId, authorId)
    if (message.bot?.kind === 'assistant') store.clear(conversationId, threadRootId, ORBIT_SENDER_ID)
  }
}

const TYPING_INTERVAL = 8000

/**
 * The reader's own signal: `typed` on every change of a composer with text sends at most once every 8 seconds for each
 * composer (the others forget a typist after 10); `sent` ends it with the message, so the next keystroke signals again.
 */
export function typingThrottle(send: (conversationId: string, threadRootId: string | null) => void, now: () => number = Date.now) {
  const sentAt = new Map<string, number>()
  return {
    typed(conversationId: string, threadRootId: string | null) {
      const key = keyOf(conversationId, threadRootId)
      const at = now()
      const last = sentAt.get(key)
      if (last !== undefined && at - last < TYPING_INTERVAL) return
      sentAt.set(key, at)
      send(conversationId, threadRootId)
    },
    sent(conversationId: string, threadRootId: string | null) {
      sentAt.delete(keyOf(conversationId, threadRootId))
    },
  }
}

/** Where the reader's signal goes: the live socket while it is open (set by `useLiveUpdates`), nowhere otherwise. */
let signal: ((frame: object) => void) | null = null
export function setTypingSocket(send: ((frame: object) => void) | null) {
  signal = send
}

export const ownTyping = typingThrottle((conversationId, threadRootId) =>
  signal?.({ type: 'typing', conversation_id: conversationId, thread_root_id: threadRootId }),
)
