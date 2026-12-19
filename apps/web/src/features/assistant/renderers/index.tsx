import type { ComponentType } from 'react'
import { AutomationReceipt } from './AutomationReceipt'
import { ChangeReceipt } from './ChangeReceipt'
import { CommentCard } from './CommentCard'
import { DatabaseRows } from './DatabaseRows'
import { DocCard } from './DocCard'
import { DocList } from './DocList'
import { MailThread } from './MailThread'
import { MailThreadList } from './MailThreadList'
import { MemberList } from './MemberList'
import { MemoryReceipt } from './MemoryReceipt'
import { TaskCard } from './TaskCard'
import { TaskList } from './TaskList'
import type { RendererProps } from './shared'

export { ToolChip } from './ToolChip'
export type { RendererProps, UndoState } from './shared'

/** The views a tool's metadata can name (`renders`). Any other name shows the plain chip. */
export const renderers: Record<string, ComponentType<RendererProps>> = {
  AutomationReceipt,
  ChangeReceipt,
  CommentCard,
  DatabaseRows,
  DocCard,
  DocList,
  MailThread,
  MailThreadList,
  MemberList,
  MemoryReceipt,
  TaskCard,
  TaskList,
}
