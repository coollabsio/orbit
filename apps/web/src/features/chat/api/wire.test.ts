import { expect, test } from 'bun:test'
import type { ChatEvent as WireEvent, ConversationRecord, MessageRecord } from '@orbit/api/generated/types.gen'
import { ApiProblem } from '@orbit/api/problem'
import { ChatError } from './types'
import { toChatError, toEvent } from './wire'

const message: MessageRecord = {
  id: 'm2',
  conversation_id: 'c1',
  thread_root_id: 'm1',
  reply_to_id: 'm0',
  reply_to: { id: 'm0', author_id: 'u1', body: 'Is it <@u2>?', sticker: false, gif: false, bot_name: null },
  forwarded: null,
  sticker_id: null,
  sticker: null,
  media: null,
  bot: null,
  blocks: null,
  call: null,
  kind: 'message',
  author_id: 'u2',
  body: '<@u1> done',
  mentions: { user_ids: ['u1'], channel: false, here: false },
  created_at: '2026-10-02T08:00:00.250Z',
  edited_at: '2026-10-02T08:01:00.000Z',
  deleted: false,
  attachments: [
    { id: 'f1', url: '/api/v1/workspaces/w1/chat/files/f1', file_name: 'plan.png', mime_type: 'image/png', size_bytes: 68, width: 640, height: 400, deleted: false },
    { id: 'f2', url: '/api/v1/workspaces/w1/chat/files/f2', file_name: 'notes.txt', mime_type: 'text/plain', size_bytes: 12, width: null, height: null, deleted: true },
  ],
  reactions: [{ emoji: '👍', user_ids: ['u1', 'u2'] }],
  pinned: true,
  also_in_channel: true,
  nonce: 'n1',
  reply_count: 2,
  last_reply_at: '2026-10-02T08:02:00.000Z',
  reply_user_ids: ['u1'],
  last_reply: { author_id: 'u1', body: 'Thanks', sticker: false, gif: false, created_at: '2026-10-02T08:02:00.000Z', bot_name: null },
}

const conversation: ConversationRecord = {
  id: 'c1',
  kind: 'private',
  name: 'plans',
  topic: '',
  category_id: null,
  position: 3,
  member_ids: ['u1', 'u2'],
  is_default: false,
  self_dm: false,
  archived: false,
  created_by: 'u2',
  created_at: '2026-10-01T00:00:00.000Z',
  last_message_at: null,
}

test('a wire message becomes a chat message with millisecond times', () => {
  expect(toEvent({ type: 'message.created', message }, 'u1')).toEqual({
    type: 'message.created',
    message: {
      id: 'm2',
      conversationId: 'c1',
      threadRootId: 'm1',
      replyToId: 'm0',
      replyTo: { id: 'm0', authorId: 'u1', body: 'Is it <@u2>?', sticker: false, gif: false, botName: null },
      forwarded: null,
      stickerId: null,
      sticker: null,
      media: null,
      kind: 'message',
      authorId: 'u2',
      body: '<@u1> done',
      mentions: { userIds: ['u1'], channel: false, here: false },
      createdAt: Date.UTC(2026, 9, 2, 8, 0, 0, 250),
      editedAt: Date.UTC(2026, 9, 2, 8, 1),
      deleted: false,
      attachments: [
        { id: 'f1', fileName: 'plan.png', mimeType: 'image/png', fileSize: 68, url: '/api/v1/workspaces/w1/chat/files/f1', deleted: false, width: 640, height: 400 },
        { id: 'f2', fileName: 'notes.txt', mimeType: 'text/plain', fileSize: 12, url: '/api/v1/workspaces/w1/chat/files/f2', deleted: true },
      ],
      reactions: [{ emoji: '👍', userIds: ['u1', 'u2'] }],
      pinned: true,
      alsoInChannel: true,
      nonce: 'n1',
      replyCount: 2,
      lastReplyAt: Date.UTC(2026, 9, 2, 8, 2),
      replyUserIds: ['u1'],
      lastReply: { authorId: 'u1', body: 'Thanks', sticker: false, gif: false, createdAt: Date.UTC(2026, 9, 2, 8, 2), botName: null },
      bot: null,
      blocks: null,
      call: null,
    },
  })
})

test('membership of a conversation depends on who reads the event', () => {
  const event: WireEvent = { type: 'conversation.changed', conversation }
  const seenBy = (userId: string) => {
    const mapped = toEvent(event, userId)
    return mapped?.type === 'conversation.changed' && mapped.conversation.isMember
  }
  expect(seenBy('u1')).toBe(true)
  expect(seenBy('u3')).toBe(false)
})

test('the other events keep their ids', () => {
  expect(toEvent({ type: 'message.deleted', conversation_id: 'c1', message_id: 'm2', thread_root_id: 'm1' }, 'u1')).toEqual({
    type: 'message.deleted',
    conversationId: 'c1',
    messageId: 'm2',
    threadRootId: 'm1',
  })
  expect(
    toEvent({ type: 'thread.changed', state: { root_id: 'm1', conversation_id: 'c1', following: true, last_read_reply_id: null, unread_replies: 2, mention_count: 1 } }, 'u1'),
  ).toEqual({ type: 'thread.changed', state: { rootId: 'm1', conversationId: 'c1', following: true, lastReadReplyId: null, unreadReplies: 2, mentionCount: 1 } })
})

test('a failed request becomes the chat error the UI knows', () => {
  const problem = (status: number, code: string) =>
    toChatError(new ApiProblem({ type: 'about:blank', title: 'x', status, code, detail: 'Why it failed.', instance: '/x', request_id: 'r' }))
  expect(problem(404, 'chat_not_found').code).toBe('not_found')
  expect(problem(403, 'chat_forbidden').code).toBe('forbidden')
  expect(problem(409, 'chat_conflict').code).toBe('conflict')
  expect(problem(422, 'chat_message_too_long').code).toBe('too_long')
  // An empty channel name or message: the dialogs treat it as `conflict`.
  expect(problem(422, 'validation_failed').code).toBe('conflict')
  expect(problem(500, 'internal_error').code).toBe('offline')
  expect(problem(403, 'chat_forbidden').message).toBe('Why it failed.')
  expect(toChatError(new TypeError('Failed to fetch')).code).toBe('offline')
  const known = new ChatError('upload_failed', 'x')
  expect(toChatError(known)).toBe(known)
})

test('a reply whose message was deleted keeps the id and has no quote', () => {
  const event = toEvent({ type: 'message.updated', message: { ...message, reply_to: null } }, 'u1')
  expect(event).toMatchObject({ message: { replyToId: 'm0', replyTo: null } })
})

test('a forward carries where the original came from', () => {
  const forwarded = { message_id: 'm0', conversation_id: 'c9', author_id: 'u3', created_at: '2026-10-01T09:30:00.000Z', bot_name: null }
  const event = toEvent({ type: 'message.created', message: { ...message, forwarded } }, 'u1')
  expect(event).toMatchObject({
    message: { forwarded: { messageId: 'm0', conversationId: 'c9', authorId: 'u3', createdAt: Date.UTC(2026, 9, 1, 9, 30) } },
  })
})

test('a message carries its sticker, and only the id once the sticker was deleted', () => {
  const sticker = { id: 's1', name: 'Party Parrot', url: '/api/v1/workspaces/w1/chat/stickers/s1/image' }
  const sent = toEvent({ type: 'message.created', message: { ...message, body: '', sticker_id: 's1', sticker } }, 'u1')
  expect(sent).toMatchObject({ message: { body: '', stickerId: 's1', sticker } })
  const deleted = toEvent({ type: 'message.updated', message: { ...message, sticker_id: 's1', sticker: null } }, 'u1')
  expect(deleted).toMatchObject({ message: { stickerId: 's1', sticker: null } })
})

test('a message carries its GIF from KLIPY, and its quote and newest reply say they are GIFs', () => {
  const media = { kind: 'gif' as const, url: 'https://static.klipy.com/a.gif', width: 498, height: 280, title: 'Wave' }
  const event = toEvent(
    {
      type: 'message.created',
      message: {
        ...message,
        body: '',
        media,
        reply_to: { ...message.reply_to!, body: '', gif: true },
        last_reply: { ...message.last_reply!, body: '', gif: true },
      },
    },
    'u1',
  )
  expect(event).toMatchObject({ message: { body: '', media, replyTo: { gif: true, sticker: false }, lastReply: { gif: true, sticker: false } } })
})

test('stickers.changed has no payload', () => {
  expect(toEvent({ type: 'stickers.changed' }, 'u1')).toEqual({ type: 'stickers.changed' })
})

test('call events are not chat events', () => {
  expect(toEvent({ type: 'call.ended', call_id: 'k1', conversation_id: 'c1' }, 'u1')).toBeNull()
})

test('the call of a call row comes through', () => {
  const call = { call_id: 'k1', started_at: 1000, ended_at: 61_000, participant_count: 2, missed: false }
  expect(toEvent({ type: 'message.created', message: { ...message, call } }, 'u1')).toMatchObject({ message: { call } })
})
