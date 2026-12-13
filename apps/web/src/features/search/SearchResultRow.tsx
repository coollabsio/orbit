// One ⌘K result row. Every kind has the same columns (glyph, title over an optional detail line, meta at the right
// edge), so titles and meta line up down the list; the kind shows in the glyph: a task its status, a doc its emoji, a
// message its author, a person their avatar.
import type { SearchItem, Teamspace, TextRange } from '@orbit/api/generated/types.gen'
import { DocumentText as FileText, Hashtag, Hierarchy, Message as MessageSquare, MessageText, Sms as Mail, TaskSquare as SquareCheck, User as Person } from 'reicon-react'
import { Emoji } from '@/components/common/Emoji'
import { UserAvatar } from '@/components/common/UserAvatar'
import { CommandShortcut } from '@/components/ui/command'
import type { Conversation } from '@/features/chat/api/types'
import { decodeMentions } from '@/features/chat/lib/mentionTokens'
import { leadToFirstMatch, splitByRanges } from '@/features/chat/components/panes/highlight'
import { highlightSegments } from '@/features/docs/searchHighlights'
import { spaceKey, spaceLabel } from '@/features/docs/pageTree'
import type { TaskStatusDef } from '@/features/tasks/api/models'
import { TaskStatusIcon } from '@/features/tasks/components/TaskStatusIcon'
import type { User } from '@/features/workspaces/models'
import { identifierOf, withoutQuotedReply } from './items'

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
  title: React.ReactNode
  detail?: React.ReactNode
  meta: React.ReactNode
}

function parts(item: SearchItem, context: RowContext): RowParts {
  const icon = (Icon: typeof FileText) => <Icon className="size-4 text-muted-foreground/70" />
  const byline = (name: string, text: React.ReactNode) => <><span className="text-foreground/70">{name}</span>{text ? <>: {text}</> : null}</>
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
        glyph: status ? <TaskStatusIcon status={status} size={14} /> : icon(SquareCheck),
        title: <Highlighted text={item.title} ranges={item.title_highlights} />,
        detail: item.snippet ? <Highlighted text={item.snippet} ranges={item.snippet_highlights} /> : undefined,
        // the ID names the project too (ORB-10 is Orbit's)
        meta: <span title={item.project_name}>{identifierOf(item.project_key, item.number)}</span>,
      }
    }
    case 'task_comment':
      return {
        glyph: icon(MessageText),
        title: item.task_title,
        detail: byline(person(item.author_id)?.name ?? 'Someone', <Highlighted text={item.snippet} ranges={item.snippet_highlights} />),
        meta: identifierOf(item.project_key, item.number) || 'Comment',
      }
    case 'project':
      return {
        glyph: <span className="size-2.5 rounded-full" style={{ background: item.color }} />,
        title: <Highlighted text={item.name} ranges={item.title_highlights} />,
        meta: `Project ${item.project_key}`,
      }
    case 'pull':
      return {
        glyph: icon(Hierarchy),
        title: <Highlighted text={item.title} ranges={item.title_highlights} />,
        meta: `${item.repository} #${item.number}`,
      }
    case 'page':
      return {
        glyph: item.icon ? <Emoji value={item.icon} className="text-[0.875rem] leading-none" /> : icon(FileText),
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
        detail: byline(person(item.author_id)?.name ?? 'Someone', <Highlighted text={item.snippet} ranges={item.snippet_highlights} />),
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
        title: item.subject || '(no subject)',
        // the sender leads the passage, as a comment's author does
        detail: byline(from?.name || from?.address || 'Unknown sender', withoutQuotedReply(item.snippet)),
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
      <span className="grid size-4 shrink-0 place-items-center" data-glyph>{row.glyph}</span>
      <span className="flex min-w-0 flex-1 flex-col gap-px">
        <span className="truncate">{row.title}</span>
        {row.detail ? <span className="truncate text-xs text-muted-foreground" data-snippet>{row.detail}</span> : null}
      </span>
      {/* a CommandShortcut, so the item leaves out its (hidden) check mark and the meta ends where every row's does */}
      <CommandShortcut className="max-w-[35%] shrink-0 truncate text-[0.6875rem] tracking-normal whitespace-nowrap text-muted-foreground/70 tabular-nums" data-meta>
        {row.meta}
      </CommandShortcut>
    </>
  )
}
