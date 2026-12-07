// One ⌘K result row. Each kind reads differently at a glance: a task its status, ID and project; a doc its emoji, space
// and passage; a message its channel, author and words; mail its sender and date; a person their avatar.
import type { SearchItem, Teamspace, TextRange } from '@orbit/api/generated/types.gen'
import { DocumentText as FileText, Hashtag, Hierarchy, Message as MessageSquare, MessageText, Sms as Mail, TaskSquare as SquareCheck, User as Person } from 'reicon-react'
import { Emoji } from '@/components/common/Emoji'
import { UserAvatar } from '@/components/common/UserAvatar'
import type { Conversation } from '@/features/chat/api/types'
import { decodeMentions } from '@/features/chat/lib/mentionTokens'
import { leadToFirstMatch, splitByRanges } from '@/features/chat/components/panes/highlight'
import { highlightSegments } from '@/features/docs/searchHighlights'
import { spaceKey, spaceLabel } from '@/features/docs/pageTree'
import type { TaskStatusDef } from '@/features/tasks/api/models'
import { TaskStatusIcon } from '@/features/tasks/components/TaskStatusIcon'
import type { User } from '@/features/workspaces/models'
import { identifierOf } from './items'

/** What rows look up beyond the result: names of people, channels and spaces, task statuses. */
export interface RowContext {
  members: readonly User[]
  conversations: readonly Conversation[]
  teamspaces: readonly Teamspace[] | undefined
  statuses: ReadonlyMap<string, TaskStatusDef>
}

/** Text with the highlight ranges in bold (plain React text nodes, no HTML). */
export function Highlighted({ text, ranges }: { text: string; ranges: readonly TextRange[] | undefined }) {
  return (
    <>
      {highlightSegments(text, ranges).map((segment, index) =>
        segment.match ? (
          <strong key={index} className="font-semibold text-foreground" data-highlight>
            {segment.text}
          </strong>
        ) : (
          segment.text
        ),
      )}
    </>
  )
}

/** A message body with its matches: mentions as names, the text before a late first match cut short. */
function MatchedBody({ body, ranges }: { body: string; ranges: readonly (readonly [number, number])[] }) {
  return (
    <>
      {leadToFirstMatch(splitByRanges(body, ranges), 40).map((segment, index) =>
        segment.match ? <strong key={index} className="font-semibold text-foreground" data-highlight>{segment.text}</strong> : segment.text,
      )}
    </>
  )
}

const dateFormat = new Intl.DateTimeFormat(undefined, { month: 'short', day: 'numeric' })
const shortDate = (value: string | number) => dateFormat.format(new Date(value))

interface RowParts {
  glyph: React.ReactNode
  lead?: React.ReactNode
  title: React.ReactNode
  detail?: React.ReactNode
  meta: React.ReactNode
}

function parts(item: SearchItem, context: RowContext): RowParts {
  const icon = (Icon: typeof FileText) => <Icon className="size-4 shrink-0 text-muted-foreground/70" />
  const channelName = (id: string) => {
    const conversation = context.conversations.find((candidate) => candidate.id === id)
    if (!conversation) return ''
    return conversation.kind === 'dm' ? 'Direct message' : `#${conversation.name}`
  }
  const person = (id: string | null | undefined) => context.members.find((member) => member.id === id)
  switch (item.kind) {
    case 'task': {
      const status = context.statuses.get(item.status_id)
      return {
        glyph: status ? <span className="grid size-4 shrink-0 place-items-center"><TaskStatusIcon status={status} size={14} /></span> : icon(SquareCheck),
        lead: identifierOf(item.project_key, item.number),
        title: <Highlighted text={item.title} ranges={item.title_highlights} />,
        detail: item.snippet ? <Highlighted text={item.snippet} ranges={item.snippet_highlights} /> : undefined,
        meta: item.project_name,
      }
    }
    case 'task_comment':
      return {
        glyph: icon(MessageText),
        lead: identifierOf(item.project_key, item.number),
        title: item.task_title,
        detail: <><span className="text-muted-foreground/70">{person(item.author_id)?.name ?? 'Someone'}: </span><Highlighted text={item.snippet} ranges={item.snippet_highlights} /></>,
        meta: 'Comment',
      }
    case 'project':
      return {
        glyph: <span className="grid size-4 shrink-0 place-items-center"><span className="size-2.5 rounded-full" style={{ background: item.color }} /></span>,
        lead: item.project_key,
        title: <Highlighted text={item.name} ranges={item.title_highlights} />,
        meta: 'Project',
      }
    case 'pull':
      return {
        glyph: icon(Hierarchy),
        lead: `#${item.number}`,
        title: <Highlighted text={item.title} ranges={item.title_highlights} />,
        meta: item.repository,
      }
    case 'page':
      return {
        glyph: item.icon ? <Emoji value={item.icon} className="grid size-4 shrink-0 place-items-center text-[0.875rem] leading-none" /> : icon(FileText),
        title: item.title ? <Highlighted text={item.title} ranges={item.title_highlights} /> : 'Untitled',
        detail: item.snippet ? <Highlighted text={item.snippet} ranges={item.snippet_highlights} /> : undefined,
        meta: item.database_title !== null
          ? `Row · ${item.database_title || 'Untitled'}`
          : spaceLabel(spaceKey(item), context.teamspaces),
      }
    case 'page_comment':
      return {
        glyph: icon(MessageText),
        title: item.page_title || 'Untitled',
        detail: <><span className="text-muted-foreground/70">{person(item.author_id)?.name ?? 'Someone'}: </span><Highlighted text={item.snippet} ranges={item.snippet_highlights} /></>,
        meta: 'Comment',
      }
    case 'conversation':
      return {
        glyph: icon(item.name ? Hashtag : Person),
        title: item.name || item.member_names.join(', '),
        detail: item.topic || undefined,
        meta: item.name ? 'Channel' : 'Direct message',
      }
    case 'message': {
      const author = person(item.message.author_id)
      const body = decodeMentions(item.message.body, context.members.map((member) => ({ id: member.id, name: member.name })), context.conversations.map((conversation) => ({ id: conversation.id, name: conversation.name })))
      // Decoding mentions moves the text, so the ranges only fit a body without mention tokens.
      const ranges = body === item.message.body ? item.ranges.map(([start = 0, end = 0]) => [start, end] as const) : []
      return {
        glyph: author ? <UserAvatar user={author} size={16} /> : icon(MessageSquare),
        title: <MatchedBody body={body} ranges={ranges} />,
        meta: [channelName(item.conversation_id), author?.name].filter(Boolean).join(' · '),
      }
    }
    case 'mail': {
      const from = item.from[0]
      return {
        glyph: icon(Mail),
        lead: <span className="max-w-[9rem] truncate">{from?.name || from?.address || ''}</span>,
        title: item.subject || '(no subject)',
        detail: item.snippet || undefined,
        meta: shortDate(item.last_message_at),
      }
    }
    case 'person': {
      const member = person(item.id)
      return {
        glyph: <UserAvatar user={member ?? { name: item.display_name, color: '#888' }} size={16} />,
        title: <Highlighted text={item.display_name} ranges={item.title_highlights} />,
        detail: item.title || undefined,
        meta: item.email,
      }
    }
  }
}

/** The inside of a result's `CommandItem`. */
export function SearchResultRow({ item, context }: { item: SearchItem; context: RowContext }) {
  const row = parts(item, context)
  return (
    <>
      {row.glyph}
      {row.lead ? <span className="min-w-[4.5rem] shrink-0 truncate text-xs text-muted-foreground tabular-nums" data-lead>{row.lead}</span> : null}
      {row.detail ? (
        <span className="flex min-w-0 flex-1 flex-col">
          <span className="truncate">{row.title}</span>
          <span className="truncate text-xs text-muted-foreground" data-snippet>{row.detail}</span>
        </span>
      ) : (
        <span className="min-w-0 flex-1 truncate">{row.title}</span>
      )}
      <span className="ml-auto max-w-[35%] shrink-0 truncate text-[0.6875rem] text-muted-foreground/70">{row.meta}</span>
    </>
  )
}
