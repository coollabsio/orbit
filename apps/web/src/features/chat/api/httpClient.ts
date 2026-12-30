import { apiClient, CONTRACT_ID, type createApiClient } from '@/api/client'
import {
  addChatMembers,
  addChatReaction,
  archiveChatChannel,
  createChatCategory,
  createChatChannel,
  clickChatAction,
  createChatWebhook,
  getChatWebhookSigningSecret,
  listChatWebhookDeliveries,
  rotateChatWebhookSigningSecret,
  setChatWebhookInteractivity,
  deleteChatWebhook,
  listChatWebhooks,
  rotateChatWebhook,
  updateChatWebhook,
  deleteChatCategory,
  deleteChatMessage,
  editChatMessage,
  followChatThread,
  forwardChatMessage,
  getChatThread,
  joinChatChannel,
  leaveChatChannel,
  listChatCategories,
  listChatConversations,
  listChatFiles,
  listChatMessages,
  listChatPins,
  getChatLinkPreview,
  listChatSearch,
  listChatStates,
  listChatThreads,
  listFollowedChatThreads,
  listUnreadChatThreads,
  markChatMessageUnread,
  moveChatItem,
  placeChatChannel,
  openChatDm,
  pinChatMessage,
  readAllChat,
  readChatConversation,
  readChatThread,
  removeChatMember,
  removeChatReaction,
  renameChatCategory,
  restoreChatRead,
  sendChatMessage,
  updateChatChannel,
  updateChatState,
} from '@orbit/api/generated/sdk.gen'
import type { ChatEvent as WireEvent, ChatFileRecord } from '@orbit/api/generated/types.gen'
import type { Notice } from '@/features/realtime/notify'
import type { PresenceEntry, PresenceMap } from '@/features/realtime/presence'
import { shrinkUpload } from '@/lib/shrinkUpload'
import type { ChatClient } from './client'
import { type LiveSocket, type LiveSocketOptions, openLiveSocket } from './liveSocket'
import { ChatError, type ChatEvent, type ConversationState } from './types'
import {
  toAttachment,
  toChatError,
  toConversation,
  toEvent,
  toFollowedThread,
  toLinkPreview,
  toMessage,
  toMessagePage,
  toState,
  toThreadPage,
  toThreadState,
  toDelivery,
  toWebhook,
} from './wire'

type ApiClient = ReturnType<typeof createApiClient>

export interface HttpChatClientOptions {
  workspaceId: string
  currentUserId: string
  client?: ApiClient
  /** A "mark as read" for one conversation goes out at most once in this time; default 1000. `0` turns it off. */
  readIntervalMs?: number
  /** The user's inbox changed on the server (a chat mention arrived, or reading a conversation read one). */
  onInboxChanged?: () => void
  /** Something the user asked to be notified about happened, and the server chose this tab over a push. */
  onNotify?: (notice: Notice) => void
  /** An event of the `mail` topic (a thread of a mailbox the user reads changed); the mail feature applies it. */
  onMailEvent?: (event: unknown) => void
  /** A call event: `call.updated` and `call.ended` of the `chat` topic, and every frame of the `call` topic. */
  onCallEvent?: (event: { type: string }) => void
  /** Opens the live socket; tests put their own in. */
  openSocket?: (options: LiveSocketOptions) => LiveSocket
  /** How long a send that could not reach the server waits for the connection to come back. Default 60000. */
  sendWaitMs?: number
}

/** The pixel size of an image file, if this browser can decode it (not SVG, for one). */
async function imageSize(file: File): Promise<{ width: number; height: number } | null> {
  if (!file.type.startsWith('image/') || typeof createImageBitmap !== 'function') return null
  try {
    const bitmap = await createImageBitmap(file)
    const size = { width: bitmap.width, height: bitmap.height }
    bitmap.close()
    return size
  } catch {
    return null
  }
}

/** A typing signal as the live socket sends it. */
interface WireTyping {
  type: 'typing'
  conversation_id: string
  thread_root_id: string | null
  user_id: string
}

/** A presence signal: what the others see of a member changed. `offline` carries nothing else. */
interface WirePresence {
  type: 'presence'
  user_id: string
  status: PresenceEntry['status'] | 'offline'
  emoji?: string | null
  text?: string | null
  expires_at?: string | null
}

function toPresence(wire: Pick<WirePresence, 'status' | 'emoji' | 'text' | 'expires_at'>): PresenceEntry | null {
  if (wire.status === 'offline') return null
  return { status: wire.status, emoji: wire.emoji ?? null, text: wire.text ?? null, expiresAt: wire.expires_at ?? null }
}

const samePresence = (a: PresenceEntry, b: PresenceEntry) =>
  a.status === b.status && a.emoji === b.emoji && a.text === b.text && a.expiresAt === b.expiresAt

/**
 * Chat on the Orbit server, for one workspace and the signed-in user. A write's response lists the events that the
 * write caused for the user; they go to the subscribers, so the cache changes the same way for the user's own writes
 * and (through the live socket) for everybody else's. The socket is open while somebody is subscribed.
 */
export function createHttpChatClient(options: HttpChatClientOptions): ChatClient {
  const { workspaceId, currentUserId: me, client = apiClient } = options
  const readIntervalMs = options.readIntervalMs ?? 1000
  const listeners = new Set<(event: ChatEvent) => void>()
  const path = { workspace_id: workspaceId }
  const at = <T extends object>(ids: T) => ({ client, path: { ...path, ...ids }, throwOnError: true as const })

  const emit = (event: ChatEvent) => {
    for (const listener of [...listeners]) listener(event)
  }

  let socket: LiveSocket | null = null
  /** Who does not show as offline, from the socket's `hello` and its presence signals. `null` before the first `hello`. */
  let presence: Map<string, PresenceEntry> | null = null
  let presenceWaiters: ((presence: PresenceMap) => void)[] = []
  /** What the tab last reported. A new connection starts as in use, so anything else goes again after each `hello`. */
  let idle = false
  let away = false

  function openSocket() {
    const url = `${(globalThis.location?.origin ?? 'http://localhost').replace(/^http/, 'ws')}/api/v1/workspaces/${workspaceId}/live`
    return (options.openSocket ?? openLiveSocket)({
      url,
      onStatus: (status) => emit({ type: 'connection', status }),
      onResync: () => emit({ type: 'resync' }),
      onHello(members) {
        const next = new Map<string, PresenceEntry>()
        for (const member of members) {
          const entry = toPresence(member)
          if (entry) next.set(member.user_id, entry)
        }
        // A reconnect: tell the subscribers who left, who came and whose status changed meanwhile.
        const previous = presence
        presence = next
        if (previous) {
          for (const userId of previous.keys()) if (!next.has(userId)) emit({ type: 'presence', userId, presence: null })
          for (const [userId, entry] of next) {
            const before = previous.get(userId)
            if (!before || !samePresence(before, entry)) emit({ type: 'presence', userId, presence: entry })
          }
        }
        for (const resolve of presenceWaiters.splice(0)) resolve(new Map(next))
        if (idle || away) socket?.send({ type: 'activity', idle, away })
      },
      onEvent(topic, event) {
        if (topic === 'presence') {
          const wire = event as WirePresence | { type: 'self' }
          if (wire.type === 'self') {
            emit({ type: 'self.changed' })
            return
          }
          const entry = toPresence(wire)
          if (entry) presence?.set(wire.user_id, entry)
          else presence?.delete(wire.user_id)
          emit({ type: 'presence', userId: wire.user_id, presence: entry })
        } else if (topic === 'inbox') {
          options.onInboxChanged?.()
        } else if (topic === 'notify') {
          options.onNotify?.(event as Notice)
        } else if (topic === 'mail') {
          options.onMailEvent?.(event)
        } else if (topic === 'call') {
          options.onCallEvent?.(event as { type: string })
        } else if (topic === 'chat') {
          const wire = event as WireEvent | WireTyping
          if (wire.type === 'call.updated' || wire.type === 'call.ended') {
            options.onCallEvent?.(wire)
          } else if (wire.type === 'typing') {
            emit({ type: 'typing', conversationId: wire.conversation_id, threadRootId: wire.thread_root_id, userId: wire.user_id })
          } else {
            const chat = toEvent(wire, me)
            if (chat) emit(chat)
          }
        }
      },
    })
  }

  /** The body of a successful call; a failure as a `ChatError`. */
  async function call<T>(request: Promise<{ data: T | undefined }>): Promise<T> {
    try {
      const { data } = await request
      if (data === undefined) throw new ChatError('offline', 'The server sent an empty response.')
      return data
    } catch (error) {
      throw toChatError(error)
    }
  }

  /**
   * A write: its events go to the subscribers before the caller gets the result. The socket sends the same events. If
   * it has delivered them already (`seq`), the response is old news: newer events can be in the cache by now, and the
   * records of the response must not go over them.
   */
  async function write<T extends { events: WireEvent[]; seq: number }>(request: Promise<{ data: T | undefined }>): Promise<T> {
    const data = await call(request)
    if (!socket?.seen(data.seq)) {
      for (const event of data.events) {
        const chat = toEvent(event, me)
        if (chat) emit(chat)
        else options.onCallEvent?.(event)
      }
    }
    return data
  }

  /**
   * "Mark as read" is called for every message that arrives in an open conversation. One request for each
   * conversation in `readIntervalMs` is enough: calls in between share the next request.
   */
  const reads = new Map<string, { last: number; next: Promise<ConversationState> | null }>()
  const sendRead = async (conversationId: string) =>
    toState((await write(readChatConversation(at({ conversation_id: conversationId })))).result)

  return {
    async listConversations() {
      const records = await call(listChatConversations(at({})))
      return records.map((record) => toConversation(record, me))
    },
    listCategories: () => call(listChatCategories(at({}))),
    async listStates() {
      return (await call(listChatStates(at({})))).map(toState)
    },
    async listMessages(conversationId, cursor = {}) {
      return toMessagePage(await call(listChatMessages({ ...at({ conversation_id: conversationId }), query: cursor })))
    },
    async getThread(rootId, cursor = {}) {
      return toThreadPage(await call(getChatThread({ ...at({ root_id: rootId }), query: cursor })))
    },
    async listThreads(conversationId) {
      return (await call(listChatThreads(at({ conversation_id: conversationId })))).map(toMessage)
    },
    async listFollowedThreads() {
      return (await call(listFollowedChatThreads(at({})))).map(toFollowedThread)
    },
    async listUnreadThreads() {
      return (await call(listUnreadChatThreads(at({})))).map(toFollowedThread)
    },
    async listPins(conversationId) {
      return (await call(listChatPins(at({ conversation_id: conversationId })))).map(toMessage)
    },
    async listFiles(conversationId) {
      return (await call(listChatFiles(at({ conversation_id: conversationId })))).map(toMessage)
    },
    async getLinkPreview(url) {
      const { preview } = await call(getChatLinkPreview({ ...at({}), query: { url } }))
      return preview ? toLinkPreview(preview) : null
    },
    async searchMessages(input) {
      const query = {
        query: input.query,
        conversation_id: input.conversationId,
        author_id: input.authorId,
        has_file: input.hasFile,
        cursor: input.cursor,
        relevant: input.relevant,
      }
      const page = await call(listChatSearch({ ...at({}), query }))
      return {
        items: page.items.map((hit) => ({
          message: toMessage(hit.message),
          conversationId: hit.conversation_id,
          ranges: hit.ranges.map(([start, end]): [number, number] => [start, end]),
        })),
        cursor: page.cursor,
      }
    },
    /** Known from the socket's first frame. */
    getPresence: () => (presence ? Promise.resolve(new Map(presence)) : new Promise((resolve) => presenceWaiters.push(resolve))),

    async sendMessage(input) {
      const body = {
        body: input.body,
        thread_root_id: input.threadRootId ?? null,
        reply_to_id: input.replyTo?.id ?? null,
        sticker_id: input.sticker?.id ?? null,
        media: input.media ?? null,
        also_in_channel: input.alsoInChannel ?? false,
        file_ids: (input.attachments ?? []).map((attachment) => attachment.id),
        nonce: input.nonce,
      }
      const send = () => write(sendChatMessage({ ...at({ conversation_id: input.conversationId }), body }))
      try {
        return toMessage((await send()).result)
      } catch (error) {
        // The request did not reach the server. The message waits for the connection and goes again; the nonce
        // makes that safe even if the first request did arrive.
        if (!(error instanceof ChatError) || !error.unreached || !socket) throw error
        const wait = new Promise<never>((_, reject) => setTimeout(() => reject(error), options.sendWaitMs ?? 60_000))
        // The socket may not know yet that the connection is gone: a new connection is the proof that it is back.
        await Promise.race([socket.reconnected(), wait])
        return toMessage((await send()).result)
      }
    },
    async forwardMessage(messageId, conversationId, nonce) {
      const body = { conversation_id: conversationId, nonce }
      return toMessage((await write(forwardChatMessage({ ...at({ message_id: messageId }), body }))).result)
    },
    async editMessage(messageId, body) {
      return toMessage((await write(editChatMessage({ ...at({ message_id: messageId }), body: { body } }))).result)
    },
    async listWebhooks(conversationId) {
      return (await call(listChatWebhooks(at({ conversation_id: conversationId })))).map(toWebhook)
    },
    async createWebhook(conversationId, input) {
      const body = { name: input.name, icon_url: input.iconUrl || null }
      const created = await call(createChatWebhook({ ...at({ conversation_id: conversationId }), body }))
      return { webhook: toWebhook(created.webhook), url: created.url }
    },
    async updateWebhook(conversationId, webhookId, input) {
      const body = { name: input.name, icon_url: input.iconUrl || null }
      return toWebhook(await call(updateChatWebhook({ ...at({ conversation_id: conversationId, webhook_id: webhookId }), body })))
    },
    async rotateWebhook(conversationId, webhookId) {
      const rotated = await call(rotateChatWebhook(at({ conversation_id: conversationId, webhook_id: webhookId })))
      return { webhook: toWebhook(rotated.webhook), url: rotated.url }
    },
    async deleteWebhook(conversationId, webhookId) {
      try {
        await deleteChatWebhook(at({ conversation_id: conversationId, webhook_id: webhookId }))
      } catch (error) {
        throw toChatError(error)
      }
    },
    async setWebhookInteractivity(conversationId, webhookId, requestUrl, events) {
      const body = { request_url: requestUrl, events }
      return toWebhook(await call(setChatWebhookInteractivity({ ...at({ conversation_id: conversationId, webhook_id: webhookId }), body })))
    },
    async webhookSigningSecret(conversationId, webhookId, rotate) {
      const ids = at({ conversation_id: conversationId, webhook_id: webhookId })
      return (await call(rotate ? rotateChatWebhookSigningSecret(ids) : getChatWebhookSigningSecret(ids))).signing_secret
    },
    async listWebhookDeliveries(conversationId, webhookId) {
      return (await call(listChatWebhookDeliveries(at({ conversation_id: conversationId, webhook_id: webhookId })))).map(toDelivery)
    },
    async clickAction(messageId, blockId, actionId) {
      await call(clickChatAction({ ...at({ message_id: messageId }), body: { block_id: blockId, action_id: actionId } }))
    },
    async deleteMessage(messageId) {
      await write(deleteChatMessage(at({ message_id: messageId })))
    },
    async setReaction(messageId, emoji, on) {
      const request = (on ? addChatReaction : removeChatReaction)(at({ message_id: messageId, emoji }))
      return toMessage((await write(request)).result)
    },
    async setPinned(messageId, pinned) {
      return toMessage((await write(pinChatMessage({ ...at({ message_id: messageId }), body: { pinned } }))).result)
    },

    markRead(conversationId) {
      const entry = reads.get(conversationId) ?? { last: 0, next: null }
      reads.set(conversationId, entry)
      if (entry.next) return entry.next
      const wait = entry.last + readIntervalMs - Date.now()
      if (wait <= 0) {
        entry.last = Date.now()
        return sendRead(conversationId)
      }
      entry.next = new Promise<void>((resolve) => setTimeout(resolve, wait)).then(() => {
        entry.next = null
        entry.last = Date.now()
        return sendRead(conversationId)
      })
      return entry.next
    },
    async markUnread(messageId) {
      return toState((await write(markChatMessageUnread(at({ message_id: messageId })))).result)
    },
    async markThreadRead(rootId) {
      return toThreadState((await write(readChatThread(at({ root_id: rootId })))).result)
    },
    async markAllRead() {
      const { result } = await write(readAllChat(at({})))
      return { states: result.states.map(toState), threads: result.threads.map(toThreadState) }
    },
    async restoreRead(previous) {
      const body = {
        states: previous.states.map((state) => ({ conversation_id: state.conversationId, last_read_message_id: state.lastReadMessageId })),
        threads: previous.threads.map((state) => ({ root_id: state.rootId, last_read_reply_id: state.lastReadReplyId })),
      }
      await write(restoreChatRead({ ...at({}), body }))
    },
    async setNotify(conversationId, notify) {
      return toState((await write(updateChatState({ ...at({ conversation_id: conversationId }), body: { notify } }))).result)
    },
    async setFavorite(conversationId, favorite) {
      return toState((await write(updateChatState({ ...at({ conversation_id: conversationId }), body: { favorite } }))).result)
    },
    async setThreadFollow(rootId, following) {
      return toThreadState((await write(followChatThread({ ...at({ root_id: rootId }), body: { following } }))).result)
    },

    async createChannel(input) {
      const body = { name: input.name, topic: input.topic ?? '', category_id: input.categoryId ?? null, kind: input.kind, member_ids: input.memberIds ?? [] }
      return toConversation((await write(createChatChannel({ ...at({}), body }))).result, me)
    },
    async updateChannel(conversationId, patch) {
      // An absent `category_id` leaves the category as it is; `null` takes the channel out of its category.
      const body = { name: patch.name, topic: patch.topic, kind: patch.kind, ...(patch.categoryId === undefined ? {} : { category_id: patch.categoryId }) }
      return toConversation((await write(updateChatChannel({ ...at({ conversation_id: conversationId }), body }))).result, me)
    },
    async archiveChannel(conversationId) {
      await write(archiveChatChannel(at({ conversation_id: conversationId })))
    },
    async joinChannel(conversationId) {
      return toConversation((await write(joinChatChannel(at({ conversation_id: conversationId })))).result, me)
    },
    async leaveChannel(conversationId) {
      await write(leaveChatChannel(at({ conversation_id: conversationId })))
    },
    async addMembers(conversationId, userIds) {
      const request = addChatMembers({ ...at({ conversation_id: conversationId }), body: { user_ids: userIds } })
      return toConversation((await write(request)).result, me)
    },
    async removeMember(conversationId, userId) {
      return toConversation((await write(removeChatMember(at({ conversation_id: conversationId, user_id: userId })))).result, me)
    },
    async openDm(userIds) {
      return toConversation((await write(openChatDm({ ...at({}), body: { user_ids: userIds } }))).result, me)
    },

    async createCategory(name) {
      return (await write(createChatCategory({ ...at({}), body: { name } }))).result
    },
    async renameCategory(categoryId, name) {
      return (await write(renameChatCategory({ ...at({ category_id: categoryId }), body: { name } }))).result
    },
    async deleteCategory(categoryId) {
      await write(deleteChatCategory(at({ category_id: categoryId })))
    },
    async placeCategory(categoryId, beforeId) {
      await write(moveChatItem({ ...at({}), body: { category_id: categoryId, before_id: beforeId } }))
    },
    async placeChannel(conversationId, categoryId, beforeId) {
      await write(placeChatChannel({ ...at({ conversation_id: conversationId }), body: { category_id: categoryId, before_id: beforeId } }))
    },

    /**
     * One request with upload progress, which `fetch` cannot report. The file waits on the server for the message that
     * names it; the size of an image goes along so the list can reserve its space.
     */
    async uploadAttachment(original, { onProgress, signal } = {}) {
      const failed = (message: string) => new ChatError('upload_failed', message)
      if (signal?.aborted) throw failed('The upload was cancelled.')
      // A video is compressed first, which can take a while: that fills the first half of the progress bar.
      const video = original.type.startsWith('video/')
      const sent = video ? (progress: number) => onProgress?.(0.5 + progress / 2) : onProgress
      let file: File
      try {
        file = await shrinkUpload(original, { signal, onProgress: video ? (progress) => onProgress?.(progress / 2) : undefined })
      } catch {
        throw failed('The upload was cancelled.')
      }
      const size = await imageSize(file)
      // A cancel while the file was compressed or measured: the listener below would never fire.
      if (signal?.aborted) throw failed('The upload was cancelled.')
      return new Promise((resolve, reject) => {
        const request = new XMLHttpRequest()
        const query = size ? `?width=${size.width}&height=${size.height}` : ''
        request.open('POST', `/api/v1/workspaces/${workspaceId}/chat/files${query}`)
        request.setRequestHeader('X-Orbit-Contract', CONTRACT_ID)
        request.withCredentials = true
        request.responseType = 'json'
        request.upload.onprogress = (event) => {
          if (event.lengthComputable) sent?.(event.loaded / event.total)
        }
        request.onload = () => {
          if (request.status === 201) resolve(toAttachment(request.response as ChatFileRecord))
          else {
            const problem = request.response as { code?: string; detail?: string } | null
            const detail = problem?.detail ?? 'The upload failed.'
            reject(problem?.code === 'storage_quota_exceeded' ? new ChatError('storage_full', detail) : failed(detail))
          }
        }
        request.onerror = () => reject(failed('The server could not be reached.'))
        request.onabort = () => reject(failed('The upload was cancelled.'))
        signal?.addEventListener('abort', () => request.abort(), { once: true })
        const body = new FormData()
        body.append('file', file)
        request.send(body)
      })
    },
    sendTyping(conversationId, threadRootId = null) {
      socket?.send({ type: 'typing', conversation_id: conversationId, thread_root_id: threadRootId })
    },
    setIdle(next, absentMs) {
      if (idle === next) return
      idle = next
      socket?.send(activityFrame(idle, away, next ? absentMs : undefined))
    },
    setAway(next, absentMs) {
      if (away === next) return
      away = next
      socket?.send(activityFrame(idle, away, next ? absentMs : undefined))
    },

    subscribe(listener) {
      listeners.add(listener)
      socket ??= openSocket()
      return () => {
        listeners.delete(listener)
        if (listeners.size > 0) return
        socket?.close()
        socket = null
        presence = null
        presenceWaiters = []
      }
    },
  }
}

/** The server takes an absence of a day at most, in whole milliseconds. */
const MAX_ABSENT_MS = 24 * 60 * 60_000

/** The activity frame; with `absentMs`, the server sends the notifications the tab showed since then to the user's other devices. */
function activityFrame(idle: boolean, away: boolean, absentMs?: number) {
  if (absentMs === undefined) return { type: 'activity', idle, away }
  return { type: 'activity', idle, away, absent_ms: Math.min(MAX_ABSENT_MS, Math.max(0, Math.round(absentMs))) }
}
