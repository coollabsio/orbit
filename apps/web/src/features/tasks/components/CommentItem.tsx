import { toast } from 'sonner'
import { Suspense, useMemo, useRef, useState } from 'react'
import { Clock, Copy, Edit as Pencil, Trash as Trash2 } from 'reicon-react'
import { cn } from 'cn'
import { Button } from '@/components/ui/button'
import { Tip } from '@/components/common/Tip'
import { Kbd } from '@/components/ui/kbd'
import { UserAvatar } from '@/components/common/UserAvatar'
import { ConfirmDeleteModal } from '@/components/common/ConfirmDeleteModal'
import { Attachments } from '@/components/common/Attachments'
import { contentEquals, trimBlocks } from '@/features/docs/editor/content'
import { uploadInlineFile } from '@/features/tasks/api/inlineFiles'
import { commentSaveAction, isEmptyRichText } from '@/features/tasks/lib/richText'
import { useNearViewport } from '@/features/tasks/lib/useNearViewport'
import { renderMarkdownBlocks } from '@/lib/markdown'
import { buildMentionTokens } from '@/lib/mentions'
// Type-only import: erased at build time, so the BlockNote chunk stays lazy.
import type { PageEditorHandle } from '@/features/docs/editor/PageEditor'
import { EditorFallback, PageEditor } from './lazyEditor'
import type { Task, TaskComment, TaskViewState, TimeEntry } from '@/features/tasks/api/models'
import { Badge } from '@/components/ui/badge'
import { formatDuration } from '@orbit/api/duration'
import { workedOnLabel } from '@/features/tasks/timeLib'
import { TimeEntryDialog } from './TimeEntryDialog'
import { useDeleteTaskComment, useUpdateTaskComment } from '@/features/tasks/api/tasks'
import { useWorkspace } from '@/features/workspaces/workspaceContext'
import { agoLabel } from '@/features/tasks/tasksLib'
import { ProfileTrigger } from '@/components/common/ProfileTrigger'
import { writeClipboard } from '@/lib/clipboard'

interface CommentItemProps {
  state: TaskViewState
  taskId: string
  /** With `spent`: the task, to edit the time logged with this comment. */
  task?: Task
  /** The time logged with this comment (`/spend`). */
  spent?: TimeEntry
  comment: TaskComment
  reply?: boolean
  /** The comment a link opened the task at (`?comment=`): marked. */
  targeted?: boolean
}

/** A task comment with author, timestamp, body, and a compact hover action row. */
export function CommentItem({ state, taskId, task, comment, spent, reply, targeted }: CommentItemProps) {
  const { workspace } = useWorkspace()
  const updateComment = useUpdateTaskComment(workspace.id, taskId)
  const deleteComment = useDeleteTaskComment(workspace.id, taskId)
  const [editing, setEditing] = useState(false)
  const [confirmDelete, setConfirmDelete] = useState(false)
  const [editingTime, setEditingTime] = useState(false)
  const editorRef = useRef<PageEditorHandle>(null)
  /** Whether the open edit changed anything (an old markdown comment is not rewritten by a plain Save). */
  const dirty = useRef(false)
  /** A saved edit shown until the server's new version arrives (no flash of the old text). */
  const [saved, setSaved] = useState<{ version: number; content: unknown[] } | null>(null)
  const shown = saved?.version === comment.version ? saved.content : null
  const author = comment.authorServiceAccountName ? undefined : state.users.find((u) => u.id === comment.authorId)
  const name = comment.authorServiceAccountName || author?.name || 'Someone'
  const mentions = useMemo(() => ({ members: state.users, candidates: state.users.filter((user) => !user.suspended), privatePage: false }), [state.users])
  const fileScope = useMemo(() => ({ workspaceId: workspace.id, taskId }), [workspace.id, taskId])
  const [bodyRef, nearScreen] = useNearViewport<HTMLDivElement>()
  const mentionTokens = useMemo(() => buildMentionTokens(state.users, []), [state.users])
  const hasBody = shown !== null || (comment.bodyJson ? !isEmptyRichText(comment.bodyJson) : comment.body.trim() !== '')

  const startEdit = () => {
    dirty.current = false
    setEditing(true)
  }
  const commitEdit = () => {
    const content = trimBlocks(editorRef.current?.getContent() ?? [])
    // an older comment can still have empty lines around its text: removing them alone is no edit
    const before = shown ?? comment.bodyJson
    const changed = dirty.current && !(before && contentEquals(content, trimBlocks(before)))
    const action = commentSaveAction({ content, changed, hasAttachments: (comment.attachments?.length ?? 0) > 0 })
    if (action === 'confirm-delete') {
      setConfirmDelete(true)
      return
    }
    if (action === 'close' && changed && isEmptyRichText(content)) {
      toast.info('The comment keeps its text. To remove it with its files, delete the comment.')
    }
    if (action === 'save') {
      setSaved({ version: comment.version, content })
      updateComment.mutate({ commentId: comment.id, bodyJson: content, version: comment.version }, { onError: () => setSaved(null) })
    }
    setEditing(false)
  }

  return (
    <>
      <article
        className={cn(
          'group/comment flex gap-2 px-3.5 py-2.5 transition-colors hover:bg-muted/40 focus-within:bg-muted/40',
          reply && 'border-t',
          targeted && 'bg-primary/10 hover:bg-primary/10 focus-within:bg-primary/10',
        )}
        data-reply={reply || undefined}
        data-comment-id={comment.id}
        data-targeted={targeted || undefined}
      >
        <ProfileTrigger userId={author?.id} name={name} kind="avatar" tabIndex={-1} className="flex shrink-0 self-start">
          <UserAvatar user={author} size={20} name={name} />
        </ProfileTrigger>
        <div className="min-w-0 flex-1">
          <div className="flex min-h-5 items-center gap-1.5">
            <ProfileTrigger userId={author?.id} name={name} className="min-w-0 truncate text-[0.8125rem] font-semibold text-foreground">
              {name}
            </ProfileTrigger>
            <span className="shrink-0 text-[0.6875rem] leading-none text-muted-foreground/70" aria-hidden="true">·</span>
            <time className="shrink-0 text-[0.6875rem] font-medium text-muted-foreground" dateTime={comment.createdAt}>
              {agoLabel(comment.createdAt)}
              {comment.editedAt ? ' (edited)' : ''}
            </time>
            {spent ? (
              <Tip label={`Logged ${formatDuration(spent.minutes)} for ${workedOnLabel(spent.worked_on)}${spent.can_edit && task ? '. Click to edit.' : ''}`}>
                <Badge
                  variant="secondary"
                  className="shrink-0 gap-1 tabular-nums"
                  data-slot="comment-time"
                  render={spent.can_edit && task ? <button type="button" onClick={() => setEditingTime(true)} /> : undefined}
                >
                  <Clock className="size-3" aria-hidden="true" />
                  {formatDuration(spent.minutes)}
                </Badge>
              </Tip>
            ) : null}
            {!editing ? (
              <div className="ml-auto flex shrink-0 items-center gap-px opacity-0 transition-opacity group-hover/comment:opacity-100 group-focus-within/comment:opacity-100 max-[899px]:opacity-100">
                <Tip label="Copy text">
                  <Button variant="ghost" size="icon-sm" className="size-6 text-muted-foreground/70" aria-label="Copy text" onClick={() => void writeClipboard(comment.body).then(() => toast('Text copied'), () => toast.error('Could not copy to the clipboard.'))}>
                    <Copy className="size-3.5" />
                  </Button>
                </Tip>
                {comment.canEdit ? (
                  <Tip label="Edit comment">
                    <Button
                      variant="ghost"
                      size="icon-sm"
                      className="size-6 text-muted-foreground/70"
                      aria-label="Edit comment"
                      onClick={startEdit}
                    >
                      <Pencil className="size-3.5" />
                    </Button>
                  </Tip>
                ) : null}
                {comment.canDelete ? (
                  <Tip label="Delete comment">
                    <Button variant="ghost" size="icon-sm" className="size-6 text-muted-foreground/70 hover:bg-destructive/10 hover:text-destructive" aria-label="Delete comment" onClick={() => setConfirmDelete(true)}>
                      <Trash2 className="size-3.5" />
                    </Button>
                  </Tip>
                ) : null}
              </div>
            ) : null}
          </div>
          {editing || hasBody ? (
            <div ref={bodyRef} data-realtime-safe={editing ? '' : undefined} className={cn('text-[0.8125rem] leading-[1.1875rem] text-foreground [overflow-wrap:anywhere]', editing ? 'mt-1.5 rounded-md border px-2 py-1' : 'mt-0.5')}>
              {/* far from the screen: the markdown copy (cheap); the editor mounts once the comment comes near */}
              {!editing && !nearScreen ? renderMarkdownBlocks(comment.body, comment.id, mentionTokens) : (
              <Suspense fallback={<EditorFallback />}>
                <PageEditor
                  // a saved edit brings a new version: start from the stored content again
                  key={`${comment.id}:${comment.version}:${editing}:${shown ? 'saved' : ''}`}
                  ref={editorRef}
                  pageId={`comment:${comment.id}`}
                  profile="task"
                  fileScope={fileScope}
                  initialContent={shown ?? comment.bodyJson ?? undefined}
                  initialMarkdown={comment.body}
                  editable={editing}
                  onChange={editing ? () => { dirty.current = true } : undefined}
                  submitShortcut={editing ? commitEdit : undefined}
                  onEscape={editing ? () => setEditing(false) : undefined}
                  uploadFile={editing ? (file) => uploadInlineFile(workspace.id, taskId, file) : undefined}
                  mentions={mentions}
                  sideMenu={false}
                  ariaLabel={editing ? 'Edit comment' : 'Comment'}
                />
              </Suspense>
              )}
            </div>
          ) : null}
          {editing ? (
            <div className="mt-1 flex items-center gap-2 text-[0.6875rem] text-muted-foreground">
              <span><Kbd className="h-4 text-[0.6875rem]">escape</Kbd> to <b className="text-foreground">cancel</b> · <Kbd className="h-4 text-[0.6875rem]">⌘ enter</Kbd> to <b className="text-foreground">save</b></span>
              <Button variant="ghost" size="xs" className="ml-auto" onClick={() => setEditing(false)}>Cancel</Button>
              <Button size="xs" onClick={commitEdit}>Save</Button>
            </div>
          ) : null}
          {comment.attachments && comment.attachments.length > 0 ? (
            <Attachments attachments={comment.attachments} hasTextContent={hasBody} />
          ) : null}
        </div>
      </article>

      {editingTime && spent && task ? <TimeEntryDialog task={task} users={state.users} currentUserId={state.currentUserId} entry={spent} onClose={() => setEditingTime(false)} /> : null}
      {confirmDelete ? (
        <ConfirmDeleteModal
          title="Delete comment?"
          description={reply ? 'This will remove the reply.' : 'This will remove the comment and its replies.'}
          onClose={() => setConfirmDelete(false)}
          onConfirm={() => {
            deleteComment.mutate({ commentId: comment.id, version: comment.version })
            setConfirmDelete(false)
          }}
        />
      ) : null}
      {updateComment.isError ? <p role="alert" className="text-xs text-destructive">Comment update failed. <Button variant="ghost" onClick={() => updateComment.variables && updateComment.mutate(updateComment.variables)}>Retry</Button></p> : null}
      {deleteComment.isError ? <p role="alert" className="text-xs text-destructive">Comment deletion failed. <Button variant="ghost" onClick={() => deleteComment.variables && deleteComment.mutate(deleteComment.variables)}>Retry</Button></p> : null}
    </>
  )
}
