import type { ChatFileRecord, ChatMediaBody, EmojibaseData, FollowedThreadRecord, KlipyItem, ThreadPage } from './chat-api'
import type { CategoryRecord, ConversationRecord, ConversationStateRecord, MemberRecord, MessagePage, MessageRecord } from './orbit'

export interface Person {
  id: string
  name: string
}

const isMember = (conversation: ConversationRecord, userId: string) => conversation.member_ids.includes(userId)
const isVisible = (conversation: ConversationRecord, userId: string) => isMember(conversation, userId) && !conversation.archived

/**
 * The count badge of a sidebar row, like the web: every unread message when notify is `all`, else mentions only. `unread`
 * makes the name bold.
 */
export function conversationBadge(
  conversation: ConversationRecord,
  state: ConversationStateRecord | undefined,
  userId: string,
): { count: number; unread: boolean } {
  if (!state || !isVisible(conversation, userId)) return { count: 0, unread: false }
  if (state.notify === 'muted') return { count: state.mention_count, unread: false }
  return { count: state.notify === 'all' ? state.unread_count : state.mention_count, unread: state.unread_count > 0 }
}

/** The Chat tab badge: the sum of the row badges, and `unread` while any row is unread (a dot when the count is 0). */
export function chatBadge(
  conversations: readonly ConversationRecord[],
  states: readonly ConversationStateRecord[],
  userId: string,
): { count: number; unread: boolean } {
  const stateById = new Map(states.map((state) => [state.conversation_id, state]))
  const rows = conversations.map((conversation) => conversationBadge(conversation, stateById.get(conversation.id), userId))
  const count = rows.reduce((total, row) => total + row.count, 0)
  return { count, unread: count > 0 || rows.some((row) => row.unread) }
}

export function conversationTitle(conversation: ConversationRecord, people: readonly Person[], userId: string): string {
  if (conversation.kind !== 'dm') return conversation.name
  const nameOf = (id: string) => people.find((person) => person.id === id)?.name ?? 'Unknown'
  if (conversation.assistant) return 'Orbit'
  if (conversation.self_dm) return `${nameOf(userId)} (you)`
  const peers = conversation.member_ids.filter((id) => id !== userId)
  return peers.length === 0 ? 'Former member' : peers.map(nameOf).join(', ')
}

export interface ChatSection {
  key: string
  title: string
  conversations: ConversationRecord[]
}

const lastActivity = (conversation: ConversationRecord) => conversation.last_message_at ?? conversation.created_at
const byPosition = (a: ConversationRecord, b: ConversationRecord) => a.position - b.position || a.name.localeCompare(b.name)
const byActivity = (a: ConversationRecord, b: ConversationRecord) => lastActivity(b).localeCompare(lastActivity(a)) || (a.id < b.id ? -1 : 1)

/**
 * The web sidebar: Favorites (when any), each category by position, "Channels" for channels without one, then Direct
 * messages by last activity with the DM to yourself first. Only joined, unarchived conversations; empty sections are left
 * out, as a phone cannot fill them.
 */
export function chatSections(
  conversations: readonly ConversationRecord[],
  categories: readonly CategoryRecord[],
  states: readonly ConversationStateRecord[],
  userId: string,
): ChatSection[] {
  const favoriteIds = new Set(states.filter((state) => state.favorite).map((state) => state.conversation_id))
  const joined = conversations.filter((conversation) => isVisible(conversation, userId))
  const favorites = joined.filter((conversation) => favoriteIds.has(conversation.id))
  const rest = joined.filter((conversation) => !favoriteIds.has(conversation.id))
  const channels = rest.filter((conversation) => conversation.kind !== 'dm')
  const categoryIds = new Set(categories.map((category) => category.id))

  const sections: ChatSection[] = [
    {
      key: 'favorites',
      title: 'Favorites',
      conversations: [
        ...favorites.filter((conversation) => conversation.kind !== 'dm').sort((a, b) => a.name.localeCompare(b.name)),
        ...favorites.filter((conversation) => conversation.kind === 'dm').sort(byActivity),
      ],
    },
    ...[...categories]
      .sort((a, b) => a.position - b.position)
      .map((category) => ({
        key: `category-${category.id}`,
        title: category.name,
        conversations: channels.filter((channel) => channel.category_id === category.id).sort(byPosition),
      })),
    {
      key: 'channels',
      title: 'Channels',
      conversations: channels.filter((channel) => !channel.category_id || !categoryIds.has(channel.category_id)).sort(byPosition),
    },
    {
      key: 'dms',
      title: 'Direct messages',
      conversations: rest
        .filter((conversation) => conversation.kind === 'dm')
        .sort((a, b) => Number(b.self_dm) - Number(a.self_dm) || byActivity(a, b)),
    },
  ]
  return sections.filter((section) => section.conversations.length > 0)
}

const MENTION = /<@([^<>\s]+)>|<#([^<>\s]+)>|<!(channel|here|orbit)>/g

/** Stored body to the text shown: `<@u1>` becomes `@Ada Lovelace`, `<#c1>` becomes `#general`. */
export function decodeMentions(body: string, people: readonly Person[], conversations: readonly Person[]): string {
  return body.replace(MENTION, (_token, userId?: string, conversationId?: string, global?: string) => {
    if (global) return global === 'orbit' ? '@Orbit' : `@${global}`
    if (userId) return `@${people.find((person) => person.id === userId)?.name ?? 'unknown'}`
    return `#${conversations.find((conversation) => conversation.id === conversationId)?.name ?? 'unknown'}`
  })
}

export interface TextPart {
  text: string
  mention: boolean
  /** `@Orbit`, the assistant: it has its own chip. */
  orbit?: true
}

/** As the web's `isMentionBoundary`: a mention ends at the text's end, a space or punctuation. */
const mentionEnds = (char: string | undefined) => !char || /\s|[.,!?;:()[\]{}"'`]/.test(char)

/**
 * Shown text split at the mentions in it, as the web marks them: `@Name` of a person, `#name` of a conversation,
 * `@here`, `@channel` and `@Orbit`. The longest name wins, so `@Ada Lovelace` beats `@Ada`.
 */
export function mentionParts(text: string, people: readonly Person[], conversations: readonly Person[]): TextPart[] {
  const labels = [...people.map((person) => `@${person.name}`), ...conversations.map((conversation) => `#${conversation.name}`), '@here', '@channel', '@Orbit']
    .filter((label) => label.length > 1)
    .sort((a, b) => b.length - a.length)
  const lower = text.toLowerCase()
  const parts: TextPart[] = []
  let plain = 0
  let cursor = 0
  while (cursor < text.length) {
    const char = text[cursor]
    // an "@" inside a word is an address (dev@orbit.test), not a mention
    const afterWord = cursor > 0 && /[\p{L}\p{N}_.+-]/u.test(text[cursor - 1])
    const label = (char === '@' || char === '#') && !afterWord ? labels.find((item) => lower.startsWith(item.toLowerCase(), cursor) && mentionEnds(text[cursor + item.length])) : undefined
    if (!label) {
      cursor += 1
      continue
    }
    if (cursor > plain) parts.push({ text: text.slice(plain, cursor), mention: false })
    parts.push(label === '@Orbit' ? { text: text.slice(cursor, cursor + label.length), mention: true, orbit: true } : { text: text.slice(cursor, cursor + label.length), mention: true })
    cursor += label.length
    plain = cursor
  }
  if (plain < text.length) parts.push({ text: text.slice(plain), mention: false })
  return parts
}

/** The action of the "Open in assistant" button under an answer of Orbit; its value is the assistant conversation. */
export const OPEN_ASSISTANT_ACTION = 'orbit_open_assistant'

/** The assistant conversation an answer of Orbit opens, or null (another message, or an integration's button). */
export function assistantConversationOf(message: Pick<MessageRecord, 'bot' | 'blocks' | 'author_id'>, readerId: string): string | null {
  // the conversation is the asker's own (the author of Orbit's message): no one else can open it
  if (message.bot?.kind !== 'assistant' || message.author_id !== readerId) return null
  for (const block of message.blocks ?? []) {
    if (block.type !== 'actions') continue
    const open = block.elements.find((element) => element.action_id === OPEN_ASSISTANT_ACTION && element.value)
    if (open?.value) return open.value
  }
  return null
}

/** The main list of a conversation holds root messages and system rows; a thread reply only when also sent to the channel. */
export const inMainList = (message: MessageRecord) => message.thread_root_id === null || message.also_in_channel

export type MessageRow =
  | { type: 'day'; key: string; at: string }
  | { type: 'new'; key: 'new' }
  | { type: 'message'; key: string; message: MessageRecord; groupStart: boolean }

const CONTINUE_WITHIN = 5 * 60_000
const GROUP_SPAN = 10 * 60_000

const groupable = (message: MessageRecord) => message.kind === 'message' && !message.deleted && !message.also_in_channel && !message.forwarded
const localDay = (iso: string) => new Date(iso).toDateString()

/**
 * The web's `buildMessageRows`: messages (ascending) to rows, with a day chip before the first message of each local
 * day, the "New" line before the first unread message of another member (`lastReadMessageId`: `undefined` for none,
 * `null` when nothing is read yet), and whether each message starts a group. `sameDayAs` leaves out the chip of that
 * day (a thread shows it in its root).
 */
export function buildMessageRows(
  messages: readonly MessageRecord[],
  options: { lastReadMessageId?: string | null; userId?: string; sameDayAs?: string } = {},
): MessageRow[] {
  const { lastReadMessageId, userId, sameDayAs } = options
  const rows: MessageRow[] = []
  let previous: MessageRecord | null = null
  let groupStartedAt = 0
  let newLinePlaced = lastReadMessageId === undefined
  for (const message of messages) {
    const at = Date.parse(message.created_at)
    const dayChanged = !previous || localDay(previous.created_at) !== localDay(message.created_at)
    if (dayChanged && !(!previous && sameDayAs && localDay(sameDayAs) === localDay(message.created_at))) rows.push({ type: 'day', key: `day-${message.created_at}`, at: message.created_at })
    const isNew = !newLinePlaced && message.kind === 'message' && message.author_id !== userId && (lastReadMessageId === null || message.id > (lastReadMessageId ?? ''))
    if (isNew) {
      rows.push({ type: 'new', key: 'new' })
      newLinePlaced = true
    }
    const continues =
      previous !== null &&
      !dayChanged &&
      !isNew &&
      groupable(previous) &&
      groupable(message) &&
      !message.reply_to_id &&
      previous.author_id === message.author_id &&
      at - Date.parse(previous.created_at) < CONTINUE_WITHIN &&
      at - groupStartedAt < GROUP_SPAN
    if (!continues) groupStartedAt = at
    rows.push({ type: 'message', key: message.nonce ?? message.id, message, groupStart: !continues })
    previous = message
  }
  return rows
}

/** The cached pages of one conversation, oldest page first, as TanStack Query keeps an infinite query. */
export interface MessagePages {
  pages: MessagePage[]
  pageParams: unknown[]
}

/**
 * Puts a new or changed message into the cached pages. A changed one replaces its copy wherever it is. A new one is
 * appended to the newest page, but only when that page reaches the present (`after` is null): otherwise it lies beyond
 * what is loaded. Thread replies stay out of the main list.
 */
export function upsertMessage(data: MessagePages, message: MessageRecord): MessagePages {
  if (!inMainList(message)) return data
  const known = data.pages.some((page) => page.items.some((item) => item.id === message.id))
  if (known) {
    return { ...data, pages: data.pages.map((page) => ({ ...page, items: page.items.map((item) => (item.id === message.id ? message : item)) })) }
  }
  const last = data.pages.at(-1)
  if (!last || last.after !== null) return data
  return { ...data, pages: [...data.pages.slice(0, -1), { ...last, items: [...last.items, message] }] }
}

export function removeMessage(data: MessagePages, messageId: string): MessagePages {
  return { ...data, pages: data.pages.map((page) => ({ ...page, items: page.items.filter((item) => item.id !== messageId) })) }
}

/** The list with `state` in place of the old state of its conversation. */
export function upsertState(states: readonly ConversationStateRecord[], state: ConversationStateRecord): ConversationStateRecord[] {
  return states.some((item) => item.conversation_id === state.conversation_id)
    ? states.map((item) => (item.conversation_id === state.conversation_id ? state : item))
    : [...states, state]
}

/** Ties a sent message to its echo, so sending twice (a retry) stores it once. Hermes has no `crypto.randomUUID`. */
export const newNonce = () => `${Date.now().toString(36)}-${Math.random().toString(36).slice(2, 12)}`

export interface MemberGroup<T> {
  label: string
  online: boolean
  people: T[]
}

/**
 * The web `memberGroups`: people who are online (idle and do not disturb too) under their role (Owner, Admin, then
 * everybody else as "Online"), everybody offline together at the end. Names sort inside a group; empty groups go.
 */
export function memberGroups<T extends Pick<MemberRecord, 'display_name' | 'role'>>(people: readonly T[], online: (person: T) => boolean): MemberGroup<T>[] {
  const sorted = [...people].sort((a, b) => a.display_name.localeCompare(b.display_name))
  const here = sorted.filter(online)
  return [
    { label: 'Owner', online: true, people: here.filter((person) => person.role === 'owner') },
    { label: 'Admin', online: true, people: here.filter((person) => person.role === 'admin') },
    { label: 'Online', online: true, people: here.filter((person) => person.role !== 'owner' && person.role !== 'admin') },
    { label: 'Offline', online: false, people: sorted.filter((person) => !online(person)) },
  ].filter((group) => group.people.length > 0)
}

// ---- who may do what

/** Workspace owners and admins manage every channel and the shared categories. */
export const isChatAdmin = (role: MemberRecord['role'] | undefined) => role === 'owner' || role === 'admin'

export interface ConversationPermissions {
  /** Edit name, topic, category and visibility. The creator, or an admin. */
  canManage: boolean
  /** `#general` cannot be archived. */
  canArchive: boolean
  /** Every workspace member is in a public channel: only a private one can be left. */
  canLeave: boolean
  /** Members of a public channel; those who manage a private one. Never `#general` or a DM. */
  canAddPeople: boolean
  /** Those who manage a private channel that is not the default one. */
  canRemovePeople: boolean
}

export function conversationPermissions(conversation: ConversationRecord, userId: string, admin: boolean): ConversationPermissions {
  const channel = conversation.kind !== 'dm'
  const member = isMember(conversation, userId)
  const manager = channel && (admin || conversation.created_by === userId)
  const canManage = manager && !conversation.archived
  const open = channel && !conversation.is_default && !conversation.archived
  return {
    canManage,
    canArchive: canManage && !conversation.is_default,
    canLeave: conversation.kind === 'private' && member,
    canAddPeople: open && (conversation.kind === 'private' ? manager : member),
    canRemovePeople: open && conversation.kind === 'private' && manager,
  }
}

/** What a conversation's `…` sheet offers, in order. The UI holds one label, icon and handler for each. */
export type ConversationAction = 'mark-read' | 'favorite' | 'notify' | 'threads' | 'pins' | 'files' | 'members' | 'edit' | 'leave' | 'archive'

/**
 * The web's `ConversationMenuItems`. The sidebar row has "Mark as read"; the conversation header has Threads, Pinned
 * messages and Files (side panes on a wide screen) and Members instead. Without a state (not a member) only what a
 * visitor can do remains.
 */
export function conversationActions(
  placement: 'row' | 'header',
  state: ConversationStateRecord | undefined,
  permissions: ConversationPermissions,
): ConversationAction[] {
  const actions: ConversationAction[] = []
  if (placement === 'header') actions.push('threads', 'pins', 'files', 'members')
  if (state) {
    if (placement === 'row' && (state.unread_count > 0 || state.mention_count > 0)) actions.push('mark-read')
    actions.push('favorite', 'notify')
  }
  if (permissions.canManage) actions.push('edit')
  if (permissions.canLeave) actions.push('leave')
  if (permissions.canArchive) actions.push('archive')
  return actions
}

/** What the long-press sheet of a message offers, in the web's order. */
export type MessageAction = 'reply' | 'thread' | 'copy' | 'pin' | 'unpin' | 'unread' | 'report' | 'block' | 'unblock' | 'edit' | 'delete'

/**
 * The web's `actionsFor`: system rows have none; a deleted message keeps "Reply in thread"; edit is for your own text
 * (not a forward, not a sticker or GIF alone); delete for your own message (Orbit's answer to you counts) or a moderator.
 * An integration's message is nobody's own: a moderator deletes it. Reactions sit above the list.
 */
export function messageActions(
  message: MessageRecord,
  userId: string,
  moderator: boolean,
  options: { inThread: boolean; canWrite: boolean; /** You blocked the author. */ authorBlocked: boolean },
): MessageAction[] {
  if (message.kind !== 'message') return []
  const own = message.author_id === userId
  const actions: MessageAction[] = []
  if (options.canWrite && !message.deleted) actions.push('reply')
  if (!options.inThread) actions.push('thread')
  if (message.deleted) return actions
  actions.push('copy', message.pinned ? 'unpin' : 'pin', 'unread')
  // an integration posts as the member who set it up: its message can be reported, but blocking it would block that member
  if (!own || message.bot) actions.push('report')
  if (!own && !message.bot) actions.push(options.authorBlocked ? 'unblock' : 'block')
  const stickerOnly = (Boolean(message.sticker_id) || Boolean(message.media)) && message.body === ''
  if (own && !message.bot && !message.forwarded && !stickerOnly) actions.push('edit')
  const answerToYou = own && message.bot?.kind === 'assistant'
  if ((own && !message.bot) || answerToYou || moderator) actions.push('delete')
  return actions
}

// ---- channels and people

export const CHANNEL_NAME_MAX = 80

/** A channel name while it is typed: lowercase, spaces become hyphens. A hyphen at the end stays for the next word. */
export function channelNameInput(value: string): string {
  return value
    .toLowerCase()
    .replace(/\s+/g, '-')
    .replace(/-{2,}/g, '-')
    .replace(/^[-#]+/, '')
    .slice(0, CHANNEL_NAME_MAX)
}

/** The name that is sent: no hyphen at the end. Empty when there is nothing to send. */
export const channelNameFinal = (value: string) => channelNameInput(value).replace(/-+$/, '')

/** People a picker offers: not you, not suspended, not in `excludeIds`; by name. */
export function pickablePeople(members: readonly MemberRecord[], userId: string, excludeIds: readonly string[] = []): Person[] {
  return members
    .filter((member) => member.user_id !== userId && !member.suspended_at && !excludeIds.includes(member.user_id))
    .map((member) => ({ id: member.user_id, name: member.display_name }))
    .sort((a, b) => a.name.localeCompare(b.name))
}

/** Who "Add people" offers for a channel: the people not in it yet, and never a guest for a public channel. */
export function addablePeople(conversation: Pick<ConversationRecord, 'kind' | 'member_ids'>, members: readonly MemberRecord[], userId: string): Person[] {
  const allowed = conversation.kind === 'public' ? members.filter((member) => member.role !== 'guest') : members
  return pickablePeople(allowed, userId, conversation.member_ids)
}

/** A channel that has a guest in it (an outside person); a DM says nothing. */
export function hasGuests(conversation: Pick<ConversationRecord, 'kind' | 'member_ids'>, members: readonly MemberRecord[]): boolean {
  if (conversation.kind === 'dm') return false
  const guests = new Set(members.filter((member) => member.role === 'guest').map((member) => member.user_id))
  return conversation.member_ids.some((id) => guests.has(id))
}

/**
 * A new message can go to yourself first, as "Name (you)" (your notes), then `pickablePeople`. As the server requires, a
 * guest is offered only when it shares an open channel with you (and, when you are a guest, everybody is).
 */
export function messageablePeople(members: readonly MemberRecord[], conversations: readonly ConversationRecord[], userId: string): Person[] {
  const me = members.find((member) => member.user_id === userId)
  const shared = new Set(conversations.filter((conversation) => conversation.kind !== 'dm' && !conversation.archived && isMember(conversation, userId)).flatMap((conversation) => conversation.member_ids))
  const reachable = members.filter((member) => (me?.role !== 'guest' && member.role !== 'guest') || shared.has(member.user_id))
  const others = pickablePeople(reachable, userId)
  return me ? [{ id: me.user_id, name: `${me.display_name} (you)` }, ...others] : others
}

export const matchPeople = (people: readonly Person[], text: string) => {
  const query = text.trim().toLowerCase().replace(/^@/, '')
  return query ? people.filter((person) => person.name.toLowerCase().includes(query)) : [...people]
}

// ---- reactions

export function hasReaction(message: MessageRecord, emoji: string, userId: string): boolean {
  return message.reactions.some((reaction) => reaction.emoji === emoji && reaction.user_ids.includes(userId))
}

/** Adds the user's reaction or takes it back; a reaction nobody holds any more is dropped. The optimistic copy of a tap. */
export function toggleReaction(message: MessageRecord, emoji: string, userId: string): MessageRecord {
  const existing = message.reactions.find((reaction) => reaction.emoji === emoji)
  if (!existing) return { ...message, reactions: [...message.reactions, { emoji, user_ids: [userId] }] }
  const userIds = existing.user_ids.includes(userId) ? existing.user_ids.filter((id) => id !== userId) : [...existing.user_ids, userId]
  return {
    ...message,
    reactions: message.reactions.flatMap((reaction) => (reaction !== existing ? [reaction] : userIds.length > 0 ? [{ emoji, user_ids: userIds }] : [])),
  }
}

const DEFAULT_QUICK_REACTIONS = ['👍', '👀', '😂']

/**
 * The quick reactions of the action sheet: the ones the user used most in the loaded messages, then the defaults. A
 * workspace emoji that is no longer in `customEmoji` (deleted) is left out.
 */
export function quickReactions(messages: readonly MessageRecord[], userId: string, customEmoji: ReadonlyMap<string, unknown>, count = 3): string[] {
  const counts = new Map<string, number>()
  for (const message of messages) {
    for (const reaction of message.reactions) {
      const name = customEmojiName(reaction.emoji)
      if (name !== null && !customEmoji.has(name)) continue
      if (reaction.user_ids.includes(userId)) counts.set(reaction.emoji, (counts.get(reaction.emoji) ?? 0) + 1)
    }
  }
  const used = [...counts.entries()].sort((a, b) => b[1] - a[1]).map(([emoji]) => emoji)
  return [...new Set([...used, ...DEFAULT_QUICK_REACTIONS])].slice(0, count)
}

/** `:party_parrot:` → `party_parrot`; anything else is a Unicode emoji. */
export const customEmojiName = (emoji: string) => /^:([a-z0-9_]{2,32}):$/.exec(emoji)?.[1] ?? null

// ---- unreads and threads

export interface UnreadConversation {
  conversation: ConversationRecord
  state: ConversationStateRecord
}

/**
 * A group of the Unreads view: a conversation's unread messages, or a thread's unread replies. `channel` is the state of
 * the thread's conversation when that conversation has its own group too.
 */
export type UnreadGroup =
  | ({ kind: 'conversation' } & UnreadConversation)
  | { kind: 'thread'; conversation: ConversationRecord; thread: FollowedThreadRecord; channel: ConversationStateRecord | null }

/** A reply that was also sent to the channel and that the channel's group shows: its thread group leaves it out. */
export function inChannelGroup(reply: MessageRecord, channel: ConversationStateRecord | null): boolean {
  return reply.also_in_channel && channel !== null && (channel.last_read_message_id === null || reply.id > channel.last_read_message_id)
}

const threadActivity = (thread: FollowedThreadRecord) => thread.last_reply?.created_at ?? thread.root.last_reply_at ?? thread.root.created_at
const groupActivity = (group: UnreadGroup) => (group.kind === 'thread' ? threadActivity(group.thread) : lastActivity(group.conversation))

/**
 * The groups of the Unreads view, newest activity first: unread conversations, and threads with unread replies (followed
 * or not, from `unreadThreads`) in conversations you are a member of. Muted and archived conversations never show here,
 * nor do their threads: the list is checked again against the live states.
 */
export function unreadGroups(
  conversations: readonly ConversationRecord[],
  states: readonly ConversationStateRecord[],
  threads: readonly FollowedThreadRecord[],
  userId: string,
): UnreadGroup[] {
  const stateById = new Map(states.map((state) => [state.conversation_id, state]))
  const conversationGroups = conversations.flatMap((conversation): UnreadGroup[] => {
    const state = stateById.get(conversation.id)
    return state && conversationBadge(conversation, state, userId).unread ? [{ kind: 'conversation', conversation, state }] : []
  })
  const threadGroups = threads.flatMap((thread): UnreadGroup[] => {
    if (thread.state.unread_replies === 0) return []
    const conversation = conversations.find((item) => item.id === thread.conversation_id)
    const state = stateById.get(thread.conversation_id)
    if (!conversation || !state || !isVisible(conversation, userId) || state.notify === 'muted') return []
    const channel = conversationGroups.some((group) => group.conversation.id === conversation.id) ? state : null
    return [{ kind: 'thread', conversation, thread, channel }]
  })
  return [...conversationGroups, ...threadGroups].sort((a, b) => groupActivity(b).localeCompare(groupActivity(a)))
}

/**
 * The newest unread messages of a group: after the read cursor (ids sort by time), not your own, not system rows. Takes
 * a conversation's `last_read_message_id` or a thread's `last_read_reply_id`.
 */
export function unreadMessages(messages: readonly MessageRecord[], cursor: string | null, userId: string, limit = 5): MessageRecord[] {
  return messages
    .filter((message) => message.kind === 'message' && !message.deleted && message.author_id !== userId && (cursor === null || message.id > cursor))
    .slice(-limit)
}

/** The Threads view: followed threads with unread replies first, then the newest reply first. */
export function sortFollowedThreads(threads: readonly FollowedThreadRecord[]): FollowedThreadRecord[] {
  const lastReplyAt = (thread: FollowedThreadRecord) => thread.last_reply?.created_at ?? thread.root.last_reply_at ?? thread.root.created_at
  return threads
    .filter((thread) => thread.state.following)
    .sort(
      (a, b) =>
        Number(b.state.unread_replies > 0) - Number(a.state.unread_replies > 0) ||
        lastReplyAt(b).localeCompare(lastReplyAt(a)) ||
        (a.root.id < b.root.id ? 1 : -1),
    )
}

/** The Threads row's badge: followed threads with unread replies. */
export const unreadThreadCount = (threads: readonly FollowedThreadRecord[]) => threads.filter((thread) => thread.state.following && thread.state.unread_replies > 0).length

/** The cached pages of a thread, oldest page first. */
export interface ThreadPages {
  pages: ThreadPage[]
  pageParams: unknown[]
}

/**
 * Puts a message into a cached thread: the root itself, or a reply of it. A new reply joins the newest page when that
 * page reaches the present.
 */
export function upsertThreadMessage(data: ThreadPages, message: MessageRecord): ThreadPages {
  const rootId = data.pages[0]?.root.id
  if (message.id === rootId) return { ...data, pages: data.pages.map((page) => ({ ...page, root: message })) }
  if (message.thread_root_id !== rootId) return data
  const known = data.pages.some((page) => page.items.some((item) => item.id === message.id))
  if (known) return { ...data, pages: data.pages.map((page) => ({ ...page, items: page.items.map((item) => (item.id === message.id ? message : item)) })) }
  const last = data.pages.at(-1)
  if (!last || last.after !== null) return data
  return { ...data, pages: [...data.pages.slice(0, -1), { ...last, items: [...last.items, message] }] }
}

// ---- search

export interface TextSegment {
  text: string
  match: boolean
}

/** Cuts the body at the `[start, end)` ranges of a search hit (UTF-16 offsets, as JavaScript counts). Overlaps merge. */
export function splitByRanges(text: string, ranges: readonly (readonly number[])[]): TextSegment[] {
  const sorted = ranges
    .map(([start = 0, end = 0]) => [Math.max(0, start), Math.min(text.length, end)] as const)
    .filter(([start, end]) => end > start)
    .sort((a, b) => a[0] - b[0])
  const segments: TextSegment[] = []
  let at = 0
  for (const [start, end] of sorted) {
    const last = segments.at(-1)
    if (start <= at && last?.match) {
      if (end > at) {
        segments[segments.length - 1] = { text: last.text + text.slice(at, end), match: true }
        at = end
      }
      continue
    }
    const from = Math.max(start, at)
    if (end <= from) continue
    if (from > at) segments.push({ text: text.slice(at, from), match: false })
    segments.push({ text: text.slice(from, end), match: true })
    at = end
  }
  if (at < text.length) segments.push({ text: text.slice(at), match: false })
  return segments
}

/** A long lead before the first match is cut to its last `lead` characters, from a word start, behind `…`. */
export function leadToFirstMatch(segments: readonly TextSegment[], lead = 60): TextSegment[] {
  const [first, ...rest] = segments
  if (!first || first.match || rest.length === 0 || first.text.length <= lead) return [...segments]
  const tail = first.text.slice(-lead)
  const wordStart = tail.search(/\s/)
  return [{ text: `…${wordStart >= 0 ? tail.slice(wordStart + 1) : tail}`, match: false }, ...rest]
}

// ---- files

export const isImage = (file: ChatFileRecord) => file.mime_type.startsWith('image/')

/** `512 B`, `12 KB`, `3.4 MB`. */
export function fileSize(bytes: number): string {
  if (bytes < 1024) return `${bytes} B`
  if (bytes < 1024 * 1024) return `${Math.round(bytes / 1024)} KB`
  return `${(bytes / (1024 * 1024)).toFixed(1)} MB`
}

/** The size of a `width`×`height` image shown in at most `maxWidth`×`maxHeight`: scaled down, never up. */
export function fitSize(width: number, height: number, maxWidth: number, maxHeight: number): { width: number; height: number } {
  if (width <= 0 || height <= 0) return { width: maxWidth, height: maxHeight }
  const scale = Math.min(1, maxWidth / width, maxHeight / height)
  // a very thin image keeps at least 1px on each side, or it would not show
  return { width: Math.max(1, Math.round(width * scale)), height: Math.max(1, Math.round(height * scale)) }
}

// ---- GIFs and stickers from KLIPY

/** What a message sends for a picked KLIPY GIF or sticker: its `full` size, with its kind and title. */
export const klipyMedia = (item: KlipyItem): ChatMediaBody => ({ kind: item.kind, url: item.full.url, width: item.full.width, height: item.full.height, title: item.title })

/**
 * The word a quote or a thread's last reply shows for a message without text: "GIF" or "Sticker" (a custom one or one
 * from KLIPY). `null` when the message has text, or neither.
 */
export function mediaLabel(ref: { body: string; gif: boolean; sticker: boolean }): string | null {
  if (ref.body.trim() !== '') return null
  return ref.gif ? 'GIF' : ref.sticker ? 'Sticker' : null
}

/** The line a list preview (Unreads, Threads, search, pins) shows for a message's GIF or sticker, with its title or name. */
export function messageMediaLabel(message: Pick<MessageRecord, 'media' | 'sticker' | 'sticker_id'>): string | null {
  if (message.media) {
    const kind = message.media.kind === 'gif' ? 'GIF' : 'Sticker'
    return message.media.title ? `${kind}: ${message.media.title}` : kind
  }
  if (message.sticker) return `Sticker: ${message.sticker.name}`
  return message.sticker_id ? 'Sticker' : null
}

/** KLIPY serves pages 1 to 50. */
export const KLIPY_LAST_PAGE = 50

/** The page after `page`, while the server says one follows. */
export const nextKlipyPage = (last: { has_next: boolean }, page: number): number | undefined => (last.has_next && page < KLIPY_LAST_PAGE ? page + 1 : undefined)

// ---- emoji

export interface EmojiEntry {
  emoji: string
  /** Shortcodes and label words the search matches. */
  names: string[]
}

export interface EmojiGroup {
  key: string
  title: string
  emojis: EmojiEntry[]
}

/** The newest emoji the server's images cover (the web's `EMOJI_VERSION`). */
export const EMOJI_VERSION = 17

/**
 * The web picker's groups from the emojibase files: by group and order, without skin-tone components and without
 * emoji newer than `EMOJI_VERSION`. Search names are the GitHub shortcodes, then the label.
 */
export function emojiGroups(data: EmojibaseData): EmojiGroup[] {
  const titled = (message: string) => message.charAt(0).toUpperCase() + message.slice(1)
  return [...data.groups]
    .filter((group) => group.key !== 'component')
    .sort((a, b) => a.order - b.order)
    .map((group) => ({
      key: group.key,
      title: titled(group.message),
      emojis: data.emojis
        .filter((entry) => entry.group === group.order && entry.version <= EMOJI_VERSION)
        .sort((a, b) => (a.order ?? 0) - (b.order ?? 0))
        .map((entry) => {
          const codes = data.shortcodes[entry.hexcode]
          return { emoji: entry.emoji, names: [...(Array.isArray(codes) ? codes : codes ? [codes] : []), entry.label.toLowerCase()] }
        }),
    }))
    .filter((group) => group.emojis.length > 0)
}

/** Names that start with the query first, then names that contain it; one result per emoji. */
export function searchEmoji(groups: readonly EmojiGroup[], query: string, limit = 64): EmojiEntry[] {
  const text = query.trim().toLowerCase().replace(/^:/, '')
  if (!text) return []
  const all = groups.flatMap((group) => group.emojis)
  const seen = new Set<string>()
  const results: EmojiEntry[] = []
  for (const starts of [true, false]) {
    for (const entry of all) {
      if (results.length >= limit) return results
      if (seen.has(entry.emoji)) continue
      if (entry.names.some((name) => (starts ? name.startsWith(text) : name.includes(text)))) {
        seen.add(entry.emoji)
        results.push(entry)
      }
    }
  }
  return results
}

const BUILT_IN = '😀 😃 😄 😁 😆 😅 😂 🙂 😉 😊 😇 😍 🤩 😘 😋 😜 🤔 🤨 😐 😑 😶 🙄 😏 😬 😌 😴 😷 🤯 😎 🤓 😕 😟 😮 😲 😳 🥺 😢 😭 😱 😤 😡 👍 👎 👏 🙌 🙏 💪 👀 👋 🤝 ✌️ 👌 ❤️ 🧡 💛 💚 💙 💜 🔥 ✨ ⭐ 🎉 🎊 ✅ ❌ ⚠️ 💯 🚀 💡 📌 📎 ☕ 🍕 🎂'

/** The picker's set when the server's emoji data cannot load. */
export const BUILT_IN_EMOJI: EmojiGroup[] = [{ key: 'common', title: 'Common', emojis: BUILT_IN.split(' ').map((emoji) => ({ emoji, names: [] })) }]

/** The standard emoji by GitHub shortcode (`rocket` → 🚀), as the web's `loadEmojiNames`: data order, first emoji of a name wins. */
export function emojiNames(data: EmojibaseData): ReadonlyMap<string, string> {
  const names = new Map<string, string>()
  for (const entry of data.emojis) {
    if (entry.version > EMOJI_VERSION) continue
    const codes = data.shortcodes[entry.hexcode]
    for (const name of Array.isArray(codes) ? codes : codes ? [codes] : []) if (!names.has(name)) names.set(name, entry.emoji)
  }
  return names
}

const SHORTCODE = /:([a-z0-9_+-]+):/g

/** Whether a body has a `:name:` that `withEmoji` might replace. */
export const hasShortcode = (text: string): boolean => /:[a-z0-9_+-]+:/.test(text)

/** The web's `withEmoji`: each `:name:` of a standard emoji becomes the emoji; other names (custom, unknown) stay text. */
export function withEmoji(text: string, names: ReadonlyMap<string, string> | null): string {
  return names ? text.replace(SHORTCODE, (code, name: string) => names.get(name) ?? code) : text
}

/** The web's `firstLine`: the first line with text, cut to `max` characters with an ellipsis. */
export function firstLine(text: string, max = 80): string {
  const line = text.split('\n').find((candidate) => candidate.trim() !== '')?.trim() ?? ''
  return line.length > max ? `${line.slice(0, max - 1).trimEnd()}…` : line
}
