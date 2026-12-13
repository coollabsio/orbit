// The preview pane of ⌘K: the selected result in context, loaded only once the selection rests (moving through the list
// never waits for it). It only reads: it marks no mail or message as read and loads no outside image.
import { useQuery } from '@tanstack/react-query'
import type { MessageRecord, SearchItem } from '@orbit/api/generated/types.gen'
import { getTask, listChatMessages } from '@orbit/api/generated/sdk.gen'
import { apiClient } from '@/api/client'
import { UserAvatar } from '@/components/common/UserAvatar'
import { splitByRanges } from '@/features/chat/components/panes/highlight'
import { decodeMentions } from '@/features/chat/lib/mentionTokens'
import { spaceKey, spaceLabel } from '@/features/docs/pageTree'
import { useDebouncedValue } from '@/lib/useDebouncedValue'
import { Highlighted, type RowContext } from './SearchResultRow'
import { identifierOf, itemKey, itemTitle, withoutQuotedReply } from './items'

/** How long the selection rests before its preview loads. */
const SETTLE_MS = 150
const DESCRIPTION_CHARS = 900

const dateTime = new Intl.DateTimeFormat(undefined, { dateStyle: 'medium', timeStyle: 'short' })

function Meta({ children }: { children: React.ReactNode }) {
  // wraps rather than cuts: the pane is narrow and a date cut short says nothing
  return <p className="mt-0.5 text-xs leading-5 break-words text-muted-foreground">{children}</p>
}

function Passage({ children }: { children: React.ReactNode }) {
  return <p className="mt-3 text-[0.8125rem] leading-relaxed whitespace-pre-wrap text-foreground/90">{children}</p>
}

function TaskPreview({ item, workspaceId, context }: { item: Extract<SearchItem, { kind: 'task' }>; workspaceId: string; context: RowContext }) {
  const task = useQuery({
    queryKey: ['workspace', workspaceId, 'search-preview', 'task', item.id],
    staleTime: 30_000,
    queryFn: async ({ signal }) => (await getTask({ client: apiClient, path: { workspace_id: workspaceId, task_id: item.id }, signal, throwOnError: true })).data,
  })
  const status = context.statuses.get(item.status_id)
  const assignees = (task.data?.assignee_ids ?? []).map((id) => context.members.find((member) => member.id === id)).filter((member) => member !== undefined)
  const description = task.data?.description.trim() ?? ''
  return (
    <>
      <Meta>{[identifierOf(item.project_key, item.number), item.project_name, status?.name].filter(Boolean).join(' · ')}</Meta>
      {assignees.length > 0 || task.data?.due_at ? (
        <div className="mt-2 flex flex-wrap items-center gap-2 text-xs text-muted-foreground">
          {assignees.map((member) => (
            <span key={member.id} className="flex items-center gap-1"><UserAvatar user={member} size={16} />{member.name}</span>
          ))}
          {task.data?.due_at ? <span>Due {new Date(task.data.due_at).toLocaleDateString()}</span> : null}
        </div>
      ) : null}
      {item.snippet ? <Passage><Highlighted text={item.snippet} ranges={item.snippet_highlights} /></Passage> : null}
      {!item.snippet && description ? <Passage>{description.length > DESCRIPTION_CHARS ? `${description.slice(0, DESCRIPTION_CHARS)}…` : description}</Passage> : null}
    </>
  )
}

function MessagePreview({ item, workspaceId, context }: { item: Extract<SearchItem, { kind: 'message' }>; workspaceId: string; context: RowContext }) {
  // A few messages before and after the hit, as the conversation shows them.
  const around = useQuery({
    queryKey: ['workspace', workspaceId, 'search-preview', 'message', item.message.id],
    staleTime: 30_000,
    enabled: !item.message.thread_root_id,
    queryFn: async ({ signal }) => (await listChatMessages({
      client: apiClient,
      path: { workspace_id: workspaceId, conversation_id: item.conversation_id },
      query: { around: item.message.id, limit: 7 },
      signal,
      throwOnError: true,
    })).data,
  })
  const messages: MessageRecord[] = around.data?.items ?? [item.message]
  const people = context.members.map((member) => ({ id: member.id, name: member.name }))
  const channels = context.conversations.map((conversation) => ({ id: conversation.id, name: conversation.name }))
  return (
    // the messages line up with the title; the one found has a bar at its edge and its words marked
    <ol className="mt-2 flex flex-col gap-2.5">
      {messages.map((message) => {
        const author = context.members.find((member) => member.id === message.author_id)
        const hit = message.id === item.message.id
        const body = decodeMentions(message.body, people, channels)
        // the ranges point into the body the search found: not into a body edited since, nor one with decoded mentions
        const marked = hit && message.body === item.message.body && body === message.body ?splitByRanges(body, item.ranges.map(([start = 0, end = 0]) => [start, end] as const)) : null
        return (
          <li key={message.id} className={hit ? '-ml-2.5 border-l-2 border-primary pl-2' : ''} data-hit={hit || undefined}>
            <div className="flex items-center gap-1.5 text-xs text-muted-foreground">
              <UserAvatar user={author ?? { name: '?', color: '#888' }} size={16} />
              <span className="font-medium text-foreground/90">{author?.name ?? 'Someone'}</span>
              <span>{dateTime.format(new Date(message.created_at))}</span>
            </div>
            <p className={hit ? 'mt-0.5 text-[0.8125rem] whitespace-pre-wrap' : 'mt-0.5 text-[0.8125rem] whitespace-pre-wrap text-foreground/70'}>
              {marked
                ? marked.map((segment, index) => (segment.match ? <strong key={index} className="font-semibold">{segment.text}</strong> : segment.text))
                : body}
            </p>
          </li>
        )
      })}
    </ol>
  )
}

function Body({ item, workspaceId, context }: { item: SearchItem; workspaceId: string; context: RowContext }) {
  switch (item.kind) {
    case 'task':
      return <TaskPreview item={item} workspaceId={workspaceId} context={context} />
    case 'message':
      return <MessagePreview item={item} workspaceId={workspaceId} context={context} />
    case 'page':
      return (
        <>
          <Meta>{item.database_title !== null ? `Row of ${item.database_title || 'Untitled'}` : spaceLabel(spaceKey(item), context.teamspaces)}</Meta>
          {item.snippet ? <Passage><Highlighted text={item.snippet} ranges={item.snippet_highlights} /></Passage> : <Passage>Only the title matches.</Passage>}
        </>
      )
    case 'task_comment':
    case 'page_comment': {
      const author = context.members.find((member) => member.id === item.author_id)
      return (
        <>
          <Meta>{`Comment by ${author?.name ?? 'someone'} · ${dateTime.format(new Date(item.created_at))}`}</Meta>
          <Passage><Highlighted text={item.snippet} ranges={item.snippet_highlights} /></Passage>
        </>
      )
    }
    case 'mail': {
      const from = item.from.map((person) => person.name || person.address).join(', ')
      const passage = withoutQuotedReply(item.snippet)
      return (
        <>
          <Meta>{from}</Meta>
          <Meta>{`${dateTime.format(new Date(item.last_message_at))} · ${item.message_count} ${item.message_count === 1 ? 'message' : 'messages'}`}</Meta>
          {passage ? <Passage>{passage}</Passage> : null}
        </>
      )
    }
    case 'conversation':
      return (
        <>
          <Meta>{item.name ? 'Channel' : 'Direct message'}</Meta>
          {item.topic ? <Passage>{item.topic}</Passage> : null}
        </>
      )
    case 'person': {
      const member = context.members.find((candidate) => candidate.id === item.id)
      return (
        <div className="mt-2 flex items-center gap-3">
          <UserAvatar user={member ?? { name: item.display_name, color: '#888' }} size={40} />
          <div className="min-w-0">
            {item.title ? <p className="truncate text-[0.8125rem]">{item.title}</p> : null}
            <Meta>{item.email}</Meta>
          </div>
        </div>
      )
    }
    case 'project':
      return <Meta>{`Project · ${item.project_key}${item.private ? ' · Private' : ''}`}</Meta>
    case 'pull':
      return <Meta>{`${item.repository} #${item.number} · ${item.state}`}</Meta>
  }
}

/** A message's conversation, as the result row names it: `#name`, or "Direct message". */
function conversationName(id: string, context: RowContext): string {
  const conversation = context.conversations.find((candidate) => candidate.id === id)
  if (!conversation) return 'Message'
  return conversation.kind === 'dm' ? 'Direct message' : `#${conversation.name}`
}

/** The pane beside the results; `item` is the selected result (none for a command or a destination). */
export function SearchPreview({ item, workspaceId, context }: { item: SearchItem | null; workspaceId: string; context: RowContext }) {
  // the selection must rest a moment before anything loads
  const settled = useDebouncedValue(item, SETTLE_MS)
  const shown = settled && item && itemKey(settled) === itemKey(item) ? settled : null
  return (
    <aside aria-label="Preview" className="hidden min-h-0 w-[18rem] shrink-0 overflow-y-auto border-l border-border/60 px-4 py-3 md:block" data-search-preview>
      {shown ? (
        <>
          <h3 className="line-clamp-2 text-[0.875rem] font-semibold">{shown.kind === 'message' ? conversationName(shown.conversation_id, context) : itemTitle(shown)}</h3>
          <Body key={itemKey(shown)} item={shown} workspaceId={workspaceId} context={context} />
        </>
      ) : (
        // a command or a destination has nothing to show; a result shows here once the selection rests on it
        item ? null : <p className="grid h-full place-items-center px-4 text-center text-xs text-muted-foreground/70">Move to a result to see it here.</p>
      )}
    </aside>
  )
}
