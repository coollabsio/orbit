import type { Category, Conversation, ConversationState, FollowedThread, Message } from '../api/types'

export interface RowBadge {
  /** Bold name. */
  bold: boolean
  /** The pink count badge; 0 hides it. */
  count: number
  /** The 6px unread square, shown when the row is unread and has no count. */
  marker: boolean
  /** The conversation has a group in the Unreads view. */
  inUnreads: boolean
}

const NO_BADGE: RowBadge = { bold: false, count: 0, marker: false, inUnreads: false }

/**
 * The spec's notification table. The counts themselves come from the client: for a muted conversation `mentionCount`
 * already holds `@user` mentions only.
 */
export function conversationBadge(conversation: Conversation, state: ConversationState | undefined): RowBadge {
  if (!state || !conversation.isMember || conversation.archived) return NO_BADGE
  if (state.notify === 'muted') return { ...NO_BADGE, count: state.mentionCount }
  const unread = state.unreadCount > 0
  const count = state.notify === 'all' ? state.unreadCount : state.mentionCount
  return { bold: unread, count, marker: unread && count === 0, inUnreads: unread }
}

export interface ChatBadges {
  /** The Unreads row: the sum of all count badges. */
  unreads: number
  /** The Threads row: followed threads with unread replies. */
  threads: number
  /** The Chat item in the app sidebar and the mobile dock. */
  total: number
  /** Something is unread, with or without a count: the Chat item shows a dot when `total` is 0. */
  unread: boolean
}

export function chatBadges(
  conversations: readonly Conversation[],
  states: readonly ConversationState[],
  followedThreads: readonly FollowedThread[],
): ChatBadges {
  const stateById = new Map(states.map((state) => [state.conversationId, state]))
  const rows = conversations.map((conversation) => conversationBadge(conversation, stateById.get(conversation.id)))
  const unreads = rows.reduce((total, row) => total + row.count, 0)
  const threads = followedThreads.filter((thread) => thread.state.following && thread.state.unreadReplies > 0).length
  const total = unreads + threads
  return { unreads, threads, total, unread: total > 0 || rows.some((row) => row.bold) }
}

export interface UnreadConversation {
  conversation: Conversation
  state: ConversationState
}

/**
 * A group of the Unreads view: a conversation's unread messages, or a thread's unread replies. `channel` is the state of
 * the thread's conversation when that conversation has its own group too.
 */
export type UnreadGroup =
  | ({ kind: 'conversation' } & UnreadConversation)
  | { kind: 'thread'; conversation: Conversation; thread: FollowedThread; channel: ConversationState | null }

/** A reply that was also sent to the channel and that the channel's group shows: its thread group leaves it out. */
export function inChannelGroup(reply: Message, channel: ConversationState | null): boolean {
  return reply.alsoInChannel && channel !== null && (channel.lastReadMessageId === null || reply.id > channel.lastReadMessageId)
}

const threadActivity = (thread: FollowedThread) => thread.lastReply?.createdAt ?? thread.root.lastReplyAt ?? thread.root.createdAt

const groupActivity = (group: UnreadGroup) => (group.kind === 'thread' ? threadActivity(group.thread) : lastActivity(group.conversation))

/**
 * The groups of the Unreads view, newest activity first: unread conversations, and threads with unread replies (followed
 * or not, from `listUnreadThreads`) in conversations the user is a member of. Muted and archived conversations never
 * show here, nor do their threads: the list is checked again against the live states.
 */
export function unreadGroups(
  conversations: readonly Conversation[],
  states: readonly ConversationState[],
  unreadThreads: readonly FollowedThread[],
): UnreadGroup[] {
  const stateById = new Map(states.map((state) => [state.conversationId, state]))
  const conversationGroups = conversations.flatMap((conversation): UnreadGroup[] => {
    const state = stateById.get(conversation.id)
    return state && conversationBadge(conversation, state).inUnreads ? [{ kind: 'conversation', conversation, state }] : []
  })
  const threadGroups = unreadThreads.flatMap((thread): UnreadGroup[] => {
    if (thread.state.unreadReplies === 0) return []
    const conversation = conversations.find((item) => item.id === thread.conversationId)
    const state = stateById.get(thread.conversationId)
    if (!conversation || !state || !conversation.isMember || conversation.archived || state.notify === 'muted') return []
    const channel = conversationGroups.some((group) => group.conversation.id === conversation.id) ? state : null
    return [{ kind: 'thread', conversation, thread, channel }]
  })
  return [...conversationGroups, ...threadGroups].sort((a, b) => groupActivity(b) - groupActivity(a))
}

export interface ChatPerson {
  id: string
  name: string
}

/** The members of a DM other than the current user. Empty for the user's own notes, or when the others left the workspace. */
export function dmPeerIds(conversation: Conversation, currentUserId: string): string[] {
  return conversation.memberIds.filter((id) => id !== currentUserId)
}

/** The DM the user opened with themselves alone: their own place for notes, drafts and links. */
export function isSelfDm(conversation: Conversation): boolean {
  return conversation.kind === 'dm' && conversation.selfDm
}

/** The one person a DM is with (yourself, for the DM with yourself): whose profile its header opens. None for a group DM. */
export function dmProfilePerson<T extends ChatPerson>(conversation: Conversation, people: readonly T[], currentUserId: string | null): T | undefined {
  if (conversation.kind !== 'dm' || !currentUserId) return undefined
  const peers = dmPeerIds(conversation, currentUserId)
  const id = peers.length === 1 ? peers[0] : isSelfDm(conversation) ? currentUserId : undefined
  return people.find((person) => person.id === id)
}

/** A DM has no name: its title is the other members' names. */
export function dmTitle(conversation: Conversation, people: readonly ChatPerson[], currentUserId: string): string {
  const nameOf = (id: string) => people.find((person) => person.id === id)?.name ?? 'Unknown'
  if (conversation.assistant) return 'Orbit'
  if (isSelfDm(conversation)) return `${nameOf(currentUserId)} (you)`
  const peers = dmPeerIds(conversation, currentUserId)
  // the other members left the workspace
  if (peers.length === 0) return 'Former member'
  return peers.map(nameOf).join(', ')
}

export function conversationTitle(conversation: Conversation, people: readonly ChatPerson[], currentUserId: string): string {
  return conversation.kind === 'dm' ? dmTitle(conversation, people, currentUserId) : conversation.name
}

export interface SidebarSection {
  key: string
  kind: 'favorites' | 'category' | 'channels' | 'dms'
  title: string
  /** Set for `kind: 'category'`. */
  category: Category | null
  conversations: Conversation[]
}

const lastActivity = (conversation: Conversation) => conversation.lastMessageAt ?? conversation.createdAt
const byPosition = (a: Conversation, b: Conversation) => a.position - b.position || a.name.localeCompare(b.name)
const byActivity = (a: Conversation, b: Conversation) => lastActivity(b) - lastActivity(a) || (a.id < b.id ? -1 : 1)

/** How many public channels the user can join but has not: the sidebar points at them, since it lists joined ones only. */
export function unjoinedChannelCount(conversations: readonly Conversation[]): number {
  return conversations.filter((conversation) => conversation.kind === 'public' && !conversation.isMember && !conversation.archived).length
}

/**
 * The scrolling list of the chat sidebar: Favorites (hidden when empty; a favorite leaves its own group), each shared
 * category by position (kept when empty, so admins can fill it), "Channels" for channels without a category (hidden
 * when empty), then Direct messages by last activity, the DM with yourself first. Only joined, unarchived
 * conversations show.
 */
export function buildSidebarSections(
  conversations: readonly Conversation[],
  categories: readonly Category[],
  states: readonly ConversationState[],
): SidebarSection[] {
  const favoriteIds = new Set(states.filter((state) => state.favorite).map((state) => state.conversationId))
  const joined = conversations.filter((conversation) => conversation.isMember && !conversation.archived)
  const favorites = joined.filter((conversation) => favoriteIds.has(conversation.id))
  const rest = joined.filter((conversation) => !favoriteIds.has(conversation.id))
  const channels = rest.filter((conversation) => conversation.kind !== 'dm')
  const categoryIds = new Set(categories.map((category) => category.id))
  const uncategorized = channels.filter((channel) => !channel.categoryId || !categoryIds.has(channel.categoryId))

  const sections: SidebarSection[] = []
  if (favorites.length > 0) {
    sections.push({
      key: 'favorites',
      kind: 'favorites',
      title: 'Favorites',
      category: null,
      conversations: [
        ...favorites.filter((conversation) => conversation.kind !== 'dm').sort((a, b) => a.name.localeCompare(b.name)),
        ...favorites.filter((conversation) => conversation.kind === 'dm').sort(byActivity),
      ],
    })
  }
  for (const category of [...categories].sort((a, b) => a.position - b.position)) {
    sections.push({
      key: `category-${category.id}`,
      kind: 'category',
      title: category.name,
      category,
      conversations: channels.filter((channel) => channel.categoryId === category.id).sort(byPosition),
    })
  }
  if (uncategorized.length > 0) {
    sections.push({
      key: 'channels',
      kind: 'channels',
      title: 'Channels',
      category: null,
      conversations: uncategorized.sort(byPosition),
    })
  }
  sections.push({
    key: 'dms',
    kind: 'dms',
    title: 'Direct messages',
    category: null,
    conversations: rest
      .filter((conversation) => conversation.kind === 'dm')
      .sort((a, b) => Number(isSelfDm(b)) - Number(isSelfDm(a)) || byActivity(a, b)),
  })
  return sections
}

/** The Threads view order: threads with unread replies first, then newest reply first. */
export function sortFollowedThreads(threads: readonly FollowedThread[]): FollowedThread[] {
  const lastReplyAt = (thread: FollowedThread) => thread.lastReply?.createdAt ?? thread.root.lastReplyAt ?? thread.root.createdAt
  return [...threads].sort(
    (a, b) =>
      Number(b.state.unreadReplies > 0) - Number(a.state.unreadReplies > 0) ||
      lastReplyAt(b) - lastReplyAt(a) ||
      (a.root.id < b.root.id ? 1 : -1),
  )
}

/**
 * Where a dragged item goes when it is dropped on a row of `items` (the channels of one section, or the categories,
 * in order): the id of the item that it comes before, or `null` for the end.
 */
export function dropBefore(items: readonly { id: string }[], dragId: string, rowId: string, zone: 'before' | 'after'): string | null {
  const others = items.filter((item) => item.id !== dragId)
  const index = others.findIndex((item) => item.id === rowId) + (zone === 'after' ? 1 : 0)
  return others[index]?.id ?? null
}
