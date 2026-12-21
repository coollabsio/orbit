import { useCommand } from '@/shortcuts/useCommand'
import { useAssistantContext } from '@/features/assistant/useAssistantContext'
import { isPaymentRequired } from '@orbit/api/problem'
import { lazy, Suspense, useCallback, useEffect, useImperativeHandle, useMemo, useRef, useState, type ReactNode, type Ref } from 'react'
import { Link, useNavigate, useSearchParams } from 'react-router'
import { useQuery, useQueryClient } from '@tanstack/react-query'
import { toast } from 'sonner'
import { ArrowLeft, ArrowSwapHorizontal, Check, Copy, Download, MoreH as Ellipsis, FolderMove, Grid, History, Lock, Star, Trash as Trash2, Unlock, Upload, People as Users } from 'reicon-react'
import { IMPORT_ACCEPT, ImportError, readImportFile } from '@orbit/editor/importFile'
import { cn } from 'cn'
import { apiClient, UNAUTHORIZED_EVENT } from '@/api/client'
import { queryKeys } from '@/api/queryKeys'
import type { Page, PageKind, PageSummary, PageVersionSummary, Teamspace } from '@orbit/api/generated/types.gen'
import { Button } from '@/components/ui/button'
import {
  DropdownMenu,
  DropdownMenuCheckboxItem,
  DropdownMenuContent,
  DropdownMenuGroup,
  DropdownMenuItem,
  DropdownMenuLabel,
  DropdownMenuSeparator,
  DropdownMenuSub,
  DropdownMenuSubContent,
  DropdownMenuSubTrigger,
  DropdownMenuTrigger,
} from '@/components/ui/dropdown-menu'
import { Input } from '@/components/ui/input'
import { Popover, PopoverContent, PopoverTrigger } from '@/components/ui/popover'
import { Spinner } from '@/components/ui/spinner'
import { Emoji } from '@/components/common/Emoji'
import { EmojiPicker } from '@/components/common/EmojiPicker'
import { Pane } from '@/components/common/Pane'
import { Tip } from '@/components/common/Tip'
import {
  conflictCurrentPage,
  conflictCurrentVersion,
  descendantsQueryOptions,
  fetchPage,
  useTrashPage,
  isPageNotFound,
  isPageVersionConflict,
  pageUploadErrorMessage,
  patchTreePage,
  reconcilePage,
  savePage,
  uploadPageFileRequest,
  useCreatePage,
} from '@/features/docs/api/pages'
import { isFavorite, usePageFavorites, useToggleFavorite } from '@/features/docs/api/favorites'
import { usePageVisit, useSetPageLock } from '@/features/docs/api/pageOptions'
import { useLastEdited } from '@/features/docs/lastEdited'
import { useRestorePageVersion } from '@/features/docs/api/pageVersions'
import { useCurrentUser } from '@/features/auth/api'
import { PageAutosaver, type AutosaveState, type PagePatch } from '@/features/docs/autosave'
import { revealCollabCursor } from '@/features/docs/collab/cursor'
import { useCollaborators } from '@/features/docs/collab/presence'
import { PresenceAvatars } from '@/features/docs/collab/PresenceAvatars'
import { collabProblemAction, collabStatusLabel, type CollabProblem, type CollabSession, type CollabState } from '@orbit/editor/collab/session'
import { useCollabSession } from '@/features/docs/collab/useCollabSession'
import { useDocPageActions } from '@/features/docs/pageActions'
import { downloadPageMarkdown, printPage } from '@/features/docs/pageExport'
import { PRIVATE_SPACE, ancestorsOf, pageTitle, removeSubtree, spaceKey, spaceLabel, teamspaceSpace, type SpaceKey } from '@/features/docs/pageTree'
import type { MoveDestination } from '@/features/docs/useMovePageTo'
import { dayLabel, timeOfDay } from '@/lib/format'
import { threadCounts, usePageThreads } from '@/features/docs/comments/api'
import { CommentsPanel, type CommentsFilter } from '@/features/docs/comments/CommentsPanel'
import { mentionableMembers } from '@/features/docs/comments/mentionable'
import { pageMentionCandidates } from '@/features/docs/editor/pageMentions'
import { useBlockDeepLink } from '@/features/docs/useBlockDeepLink'
import { useTeamMembers } from '@/features/workspaces/api'
import { announceWorkspaceReadOnly, useWorkspaceReadOnly } from '@/features/workspaces/billing'
import { Comment as CommentIcon } from 'reicon-react'
import { loadPageEditor } from '@/features/docs/editor/loadPageEditor'
// Type-only imports: erased at build time, so the BlockNote chunk stays lazy.
import type { PageEditorHandle } from '@/features/docs/editor/PageEditor'
import type { PageRef } from '@/features/docs/editor/pageEditorContext'
import { CoverBanner } from './CoverBanner'
import { CoverSourcePanel } from './CoverSourcePanel'
import { PageHistoryPane } from './PageHistoryPane'
import { MoveToDialog } from './MoveToDialog'
import { PageLinkDialog } from './PageLinkDialog'
import { DatabasePage } from '@/features/docs/database/DatabasePage'
import { createLink, patchDatabaseRow, useIsTemplate } from '@/features/docs/database/api'
import { PropertyList } from '@/features/docs/database/PropertyList'

const PageEditor = lazy(() => loadPageEditor().then((module) => ({ default: module.PageEditor })))

const editorSpinner = (
  <div className="flex justify-center py-10" data-testid="editor-loading">
    <Spinner className="text-muted-foreground" />
  </div>
)

/** What the docs page needs from the open editor to trash it safely. */
export interface DocEditorControl {
  /** Saves queued metadata edits and resolves with the version to send as `expected_version`. */
  flush: () => Promise<number>
  /** Drops queued edits and stops autosaving (the page is gone). */
  dispose: () => void
  /**
   * The user is trashing this page (or an ancestor) here: the socket's "page gone" close that follows is expected and
   * must not show the "moved to the trash" notice. Returns an undo for when the request fails.
   */
  expectGone: () => () => void
}

interface DocEditorProps {
  workspaceId: string
  /**
   * Live page query data: newer title/icon/cover from realtime refreshes are applied when there are no local edits.
   * Content is not taken from here after mount: it syncs through the collaborative document.
   */
  page: Page
  pages: PageSummary[]
  /** For the space breadcrumb and the "Move to" menu (undefined while loading). */
  teamspaces?: Teamspace[]
  onRequestTrash: (pageId: string) => void
  /** Moves the page (with its sub-pages) to the end of another space's root. */
  onRequestMove?: (pageId: string, destination: MoveDestination) => void
  /** The page went away while open (trashed or out of reach elsewhere); the editor is leaving for /docs. */
  onGone?: (pageId: string) => void
  controlRef?: Ref<DocEditorControl>
  /** Shows the page as a database row's side peek instead of the main pane. */
  peek?: DocEditorPeek
}

/** A row page in the side peek (spec 7.5): the peek's controls replace the page path, the favorite star and the page menu. */
export interface DocEditorPeek {
  /** Controls at the start of the header (close, full page, previous and next row). */
  start: ReactNode
  /** Controls at the end of the header (copy link, the row menu). */
  end: ReactNode
  /** The view the peek was opened from: the property list follows its order. */
  viewId: string
  /** A row just created: the title takes the focus. */
  focusTitle: boolean
  /** The row went away (trashed, out of reach): close the peek instead of leaving for /docs. */
  onLeave: () => void
}

type Cover = { url: string | null; position: string | null }

/** The REST-saved part of a page (content syncs live and is never compared here). */
function sameEditable(a: Page, b: Page): boolean {
  return a.title === b.title && a.icon === b.icon && a.cover_url === b.cover_url && a.cover_position === b.cover_position
}

const STATUS_DOT: Record<CollabState['status'], string> = {
  live: 'bg-emerald-500',
  connecting: 'bg-amber-400 animate-pulse',
  reset: 'bg-amber-400 animate-pulse',
  offline: 'bg-amber-500',
  lost: 'bg-destructive',
  error: 'bg-destructive',
}

/** Banners for sync problems the user has to act on. */
type SyncNotice = 'too-large' | 'protocol' | 'reconnect-failed' | null

export function DocEditor({ workspaceId, page, pages, teamspaces, onRequestTrash, onRequestMove, onGone, controlRef, peek }: DocEditorProps) {
  const navigate = useNavigate()
  const queryClient = useQueryClient()
  const createPage = useCreatePage(workspaceId)
  // a peek is a preview over another page, which keeps the context
  useAssistantContext(peek ? null : { type: 'doc', id: page.id })
  const favoritesQuery = usePageFavorites(workspaceId)
  const toggleFavorite = useToggleFavorite(workspaceId)
  const editorRef = useRef<PageEditorHandle>(null)
  const navigateRef = useRef(navigate)
  useEffect(() => {
    navigateRef.current = navigate
  })
  const pageId = page.id
  /** A row template opened as a page: it is never a favorite (the server refuses it). */
  const template = useIsTemplate(workspaceId, page.database_id ?? null, pageId)
  /** A database page has no document: the table replaces the editor, comments and history. */
  const isDatabase = page.kind === 'database'
  const pageActions = useDocPageActions()
  // A database row and its sub-pages are not in the tree: the server lists their sub-pages.
  const inTree = pages.some((item) => item.id === pageId)
  const serverSubPages = useQuery({ ...descendantsQueryOptions(workspaceId, pageId), enabled: !inTree && !isDatabase })
  const hasChildren = inTree ? pages.some((item) => item.parent_id === pageId) : (serverSubPages.data?.length ?? 0) > 0

  const [title, setTitle] = useState(page.title)
  const [icon, setIcon] = useState(page.icon)
  const [cover, setCover] = useState<Cover>({ url: page.cover_url, position: page.cover_position })
  const [saveState, setSaveState] = useState<AutosaveState>({ status: 'idle', conflict: null, error: null })
  const [coverPanelOpen, setCoverPanelOpen] = useState(false)
  const [iconPickerOpen, setIconPickerOpen] = useState(false)
  const [addIconOpen, setAddIconOpen] = useState(false)
  /** The page picker of "Link a page", or the database picker of "Linked view of database". */
  const [linkKind, setLinkKind] = useState<'page' | 'database' | null>(null)
  const [moveOpen, setMoveOpen] = useState(false)
  const [historyOpen, setHistoryOpen] = useState(false)
  // A database has no history; the peek has no room for it (the full row page has it).
  useCommand('docs.history', () => setHistoryOpen((open) => !open), { enabled: !isDatabase && !peek })
  const [fullWidth, setFullWidth] = useState(page.full_width)
  const setPageLock = useSetPageLock(workspaceId)
  /** Locked pages are read-only here (the server refuses edits too, see `POST .../lock`). */
  const locked = page.locked_at !== null
  // Orbit Cloud without a subscription: the server drops edits, so offer none.
  const workspaceReadOnly = useWorkspaceReadOnly()
  const readOnly = locked || workspaceReadOnly
  usePageVisit(workspaceId, page.id)
  const restoreVersion = useRestorePageVersion(workspaceId, page.id)
  const pickResolver = useRef<((pageId: string | null) => void) | null>(null)
  /** Last server state the local copy is known to be based on. */
  const baseline = useRef(page)
  const titleRef = useRef(title)
  const me = useCurrentUser()
  const selfId = me.data?.id ?? null
  // Comments: header button + badge, the panel (Open / Resolved) and inbox deep links (`?thread=<id>`).
  const threadsQuery = usePageThreads(workspaceId, page.id)
  const counts = threadCounts(threadsQuery.data)
  const membersQuery = useTeamMembers(workspaceId)
  const [commentsOpen, setCommentsOpen] = useState(false)
  const [commentsFilter, setCommentsFilter] = useState<CommentsFilter>('open')
  const [commentsList, setCommentsList] = useState<HTMLDivElement | null>(null)
  const [peekSlot, setPeekSlot] = useState<HTMLDivElement | null>(null)
  const [searchParams, setSearchParams] = useSearchParams()
  // A database page has no comments and no body: on `/docs/<database>?row=<row>&thread=<id>` the deep links belong to
  // the row peek's editor, so the database page's editor leaves them alone.
  const threadParam = isDatabase ? null : searchParams.get('thread')
  // Inbox page mentions link to the mentioned block (`?block=<id>`).
  useBlockDeepLink(isDatabase ? null : page.id)
  const [showThreadId, setShowThreadId] = useState<string | null>(null)
  useEffect(() => {
    if (!threadParam) return
    setShowThreadId(threadParam)
    setCommentsOpen(true)
    setSearchParams(
      (current) => {
        const next = new URLSearchParams(current)
        next.delete('thread')
        return next
      },
      { replace: true },
    )
  }, [threadParam, setSearchParams])
  const linkedThread = showThreadId ? threadsQuery.data?.find((thread) => thread.id === showThreadId) : undefined
  useEffect(() => {
    if (linkedThread) setCommentsFilter(linkedThread.resolved ? 'resolved' : 'open')
  }, [linkedThread])
  // Only the local awareness entry: the server stamps every peer's name and color (unique on the page) from their
  // session, so the color here is a placeholder. The id hides the user's own other tabs from the block markers.
  const collabUser = useMemo(
    () => ({ id: me.data?.id, name: me.data?.display_name ?? 'Me', color: '#737373' }),
    [me.data?.display_name, me.data?.id],
  )
  /** Bumped after a 4409 reset (or "Reload page" on a sync error): drops the local document and reconnects. */
  const [generation, setGeneration] = useState(0)
  const [notice, setNotice] = useState<SyncNotice>(null)
  /** The page went away while open (trashed, access removed): the editor turns read-only until we leave. */
  const [lost, setLost] = useState(false)
  const expectGone = useRef(0)
  const sessionRef = useRef<CollabSession | null>(null)

  const [saver] = useState(
    () =>
      new PageAutosaver({
        version: page.version,
        save: (patch, expectedVersion) => savePage(apiClient, workspaceId, pageId, { ...patch, expected_version: expectedVersion }),
        onSaved: (saved) => {
          baseline.current = saved
          reconcilePage(queryClient, workspaceId, saved)
          // The tree follows the title being typed, not the one that was just saved.
          patchTreePage(queryClient, workspaceId, pageId, { title: titleRef.current })
          if (page.database_id) {
            patchDatabaseRow(queryClient, workspaceId, page.database_id, pageId, {
              title: titleRef.current,
              icon: saved.icon,
              version: saved.version,
              updated_at: saved.updated_at,
              updated_by: saved.updated_by,
            })
          }
        },
        onStateChange: setSaveState,
        conflictOf: (error) =>
          isPageVersionConflict(error) ? { currentVersion: conflictCurrentVersion(error), current: conflictCurrentPage(error) } : null,
        // Our edits sit on `baseline`; a server change that left those fields alone (e.g. a move) is safe to save over.
        rebaseOnto: (current) => {
          if (!sameEditable(current, baseline.current)) return false
          baseline.current = current
          return true
        },
      }),
  )

  /** Takes the server's title/icon/cover (content arrives through the collaborative document on its own). */
  const applyServerPage = useCallback(
    (server: Page) => {
      setTitle(server.title)
      titleRef.current = server.title
      setIcon(server.icon)
      setCover({ url: server.cover_url, position: server.cover_position })
      saver.adoptVersion(server.version)
      baseline.current = server
    },
    [saver],
  )

  // Full width follows the server unless a toggle of ours is still being saved.
  useEffect(() => {
    if (!saver.hasUnsavedChanges()) setFullWidth(page.full_width)
  }, [page.full_width, saver])

  // Locked meanwhile (by anyone): unsaved title/icon/cover edits can never be saved, so take the server's state.
  useEffect(() => {
    if (!locked || !saver.hasUnsavedChanges()) return
    saver.discard(page.version)
    applyServerPage(page)
    // Runs when the lock arrives, not on every page refresh.
    // eslint-disable-next-line react-hooks/exhaustive-deps
  }, [locked, saver])

  // Remote metadata updates (realtime refetch, move, another tab): apply them unless there are local edits to protect.
  useEffect(() => {
    if (page.version <= saver.version) return
    if (sameEditable(page, baseline.current)) {
      // Only metadata changed (e.g. the page was moved): keep editing on top of the new version.
      saver.adoptVersion(page.version)
      baseline.current = page
      return
    }
    // With local edits the next save surfaces the conflict instead.
    if (saver.hasUnsavedChanges() || saver.state.status === 'conflict') return
    applyServerPage(page)
  }, [page, saver, applyServerPage])

  /** The page is gone for this user (trashed, moved out of reach): say so and leave for /docs. */
  const leavePage = (problem: 'gone' | 'forbidden') => {
    setLost(true)
    saver.dispose()
    // Our own "Move to trash" already navigates and toasts.
    if (expectGone.current > 0) return
    const name = titleRef.current.trim() || 'Untitled'
    toast.info(problem === 'gone' ? `“${name}” was moved to the trash.` : `You no longer have access to “${name}”.`)
    // Drop it from the tree now so /docs does not land on it again; the refetch brings the real state.
    queryClient.setQueryData(queryKeys.pages.tree(workspaceId), (tree: PageSummary[] | undefined) => tree && removeSubtree(tree, pageId))
    void queryClient.invalidateQueries({ queryKey: queryKeys.pages.tree(workspaceId) })
    void queryClient.invalidateQueries({ queryKey: queryKeys.pages.favorites(workspaceId) })
    if (peek) {
      peek.onLeave()
      return
    }
    onGone?.(pageId)
    navigateRef.current('/docs', { replace: true })
  }

  /** 4409: the server's document was reset. Load the page again (new epoch) and open a fresh session. */
  const reopen = async () => {
    setNotice(null)
    try {
      const fresh = await fetchPage(apiClient, workspaceId, pageId)
      reconcilePage(queryClient, workspaceId, fresh)
      setGeneration((current) => current + 1)
    } catch (error) {
      if (isPageNotFound(error)) leavePage('gone')
      else setNotice('reconnect-failed')
    }
  }

  const onCollabProblem = (problem: CollabProblem) => {
    switch (collabProblemAction(problem)) {
      case 'leave':
        leavePage(problem === 'gone' ? 'gone' : 'forbidden')
        break
      case 'unauthorized':
        // The same path as any 401 from the API: clear the session and go to the login page.
        window.dispatchEvent(new Event(UNAUTHORIZED_EVENT))
        break
      case 'reopen':
        void reopen()
        break
      case 'read-only':
        announceWorkspaceReadOnly()
        void reopen()
        break
      case 'rate-limited':
        toast.warning('Too many changes at once. Syncing again in a few seconds.', { id: `collab-rate-${pageId}` })
        break
      case 'notice':
        setNotice(problem === 'too-large' ? 'too-large' : 'protocol')
        break
    }
  }

  /** Handshakes keep failing before the upgrade: a REST read tells a trashed page (404) or ended session (401). */
  const probePage = async () => {
    try {
      await fetchPage(apiClient, workspaceId, pageId)
    } catch (error) {
      // A 401 is handled by the API client (login redirect); a 404 means the page is gone for us.
      if (isPageNotFound(error)) sessionRef.current?.fail('gone')
    }
  }

  const collab = useCollabSession({
    workspaceId,
    kind: 'pages',
    id: pageId,
    epoch: page.collab_epoch,
    generation,
    user: collabUser,
    onProblem: onCollabProblem,
    onProbe: () => void probePage(),
    enabled: !isDatabase,
  })
  useEffect(() => {
    sessionRef.current = collab.session
  }, [collab.session])
  const collaborators = useCollaborators(collab.connection?.provider.awareness ?? null, selfId)
  const people = useMemo(() => {
    const avatars = new Map(membersQuery.data?.map((member) => [member.id, member.avatarUrl]))
    return collaborators.map((person) => ({ ...person, avatarUrl: avatars.get(person.id) }))
  }, [collaborators, membersQuery.data])
  const lastEdited = useLastEdited(
    page,
    collab.connection,
    collab.state.ready,
    me.data ? { id: me.data.id, name: me.data.display_name } : null,
  )

  // Flush on unmount (route change, page switch) and when the tab is hidden or closed.
  useEffect(() => {
    const onBeforeUnload = (event: BeforeUnloadEvent) => {
      // Content edits made while offline live only in this tab (no offline storage yet).
      const unsyncedContent = sessionRef.current?.hasUnsyncedChanges() ?? false
      if (!saver.hasUnsavedChanges() && !unsyncedContent) return
      void saver.flush()
      event.preventDefault()
    }
    const onVisibility = () => {
      if (document.visibilityState === 'hidden') void saver.flush()
    }
    window.addEventListener('beforeunload', onBeforeUnload)
    document.addEventListener('visibilitychange', onVisibility)
    return () => {
      window.removeEventListener('beforeunload', onBeforeUnload)
      document.removeEventListener('visibilitychange', onVisibility)
      // Nothing shows this editor's status after unmount, so report a failed final save here.
      void saver.flush().then(() => {
        if (!saver.hasUnsavedChanges()) return
        const name = titleRef.current.trim() || 'Untitled'
        toast.error(`Your last edits to “${name}” were not saved.`, {
          action: { label: 'Open', onClick: () => navigateRef.current(`/docs/${pageId}`) },
        })
      })
    }
    // `pageId` is fixed for this editor (it is keyed by page), and `navigate` is read through a ref: under
    // BrowserRouter it changes on every location change, which must not run this cleanup early.
    // eslint-disable-next-line react-hooks/exhaustive-deps
  }, [saver])

  useImperativeHandle(
    controlRef,
    () => ({
      flush: async () => {
        await saver.flush()
        return saver.version
      },
      dispose: () => saver.dispose(),
      expectGone: () => {
        expectGone.current += 1
        let undone = false
        return () => {
          if (undone) return
          undone = true
          expectGone.current -= 1
        }
      },
    }),
    [saver],
  )

  const changeTitle = (next: string) => {
    setTitle(next)
    titleRef.current = next
    saver.update({ title: next })
    patchTreePage(queryClient, workspaceId, pageId, { title: next })
    if (page.database_id) patchDatabaseRow(queryClient, workspaceId, page.database_id, pageId, { title: next })
  }

  const changeIcon = (next: string | null) => {
    setIcon(next)
    saver.update({ icon: next })
    patchTreePage(queryClient, workspaceId, pageId, { icon: next })
    if (page.database_id) patchDatabaseRow(queryClient, workspaceId, page.database_id, pageId, { icon: next })
    void saver.flush()
  }

  const changeCover = (patch: { cover_url?: string | null; cover_position?: string | null }) => {
    setCover((current) => ({
      url: patch.cover_url !== undefined ? patch.cover_url : current.url,
      position: patch.cover_position !== undefined ? patch.cover_position : current.position,
    }))
    saver.update(patch)
    void saver.flush()
  }

  const toggleFullWidth = () => {
    const next = !fullWidth
    setFullWidth(next)
    saver.update({ full_width: next })
    void saver.flush()
  }

  const toggleLock = (next: boolean) => {
    setPageLock.mutate(
      { pageId, locked: next },
      {
        onSuccess: () => toast.success(next ? 'Page locked. Nobody can edit it until it is unlocked.' : 'Page unlocked.'),
        onError: () => toast.error(next ? 'Could not lock the page.' : 'Could not unlock the page.'),
      },
    )
  }

  const reloadFromServer = async () => {
    try {
      const fresh = await fetchPage(apiClient, workspaceId, pageId)
      saver.discard(fresh.version)
      reconcilePage(queryClient, workspaceId, fresh)
      applyServerPage(fresh)
    } catch {
      toast.error('Could not load the latest version of this page.')
    }
  }

  const overwrite = () => {
    const local: PagePatch = { title, icon, cover_url: cover.url, cover_position: cover.position }
    void saver.overwrite(local)
  }

  /**
   * Restores a history version: saves pending title/icon/cover edits first (the restore must not race them), then
   * takes the restored metadata. The content needs nothing here: the server replaces the collaborative document and
   * every open editor (this one included) receives it live. Errors are toasted; resolves to whether it worked.
   */
  const restoreFromHistory = async (version: PageVersionSummary): Promise<boolean> => {
    await saver.flush()
    if (saver.hasUnsavedChanges() || saver.state.status === 'conflict' || saver.state.status === 'error') {
      toast.error('Your latest edits are not saved yet. Resolve that before restoring a version.')
      return false
    }
    try {
      const restored = await restoreVersion.mutateAsync({ versionId: version.id, expectedVersion: saver.version })
      // Title typing during the request is dropped: the restored page is the new base.
      saver.discard(restored.version)
      applyServerPage(restored)
      setHistoryOpen(false)
      toast.success(`Restored the version from ${dayLabel(version.created_at).toLowerCase()}, ${timeOfDay(version.created_at)}.`)
      return true
    } catch (error) {
      if (isPageVersionConflict(error)) {
        toast.error('This page changed in the meantime. Try again.')
        void queryClient.invalidateQueries({ queryKey: queryKeys.pages.detail(workspaceId, pageId) })
      } else {
        toast.error('Could not restore this version.')
      }
      return false
    }
  }

  const readCurrent = () => ({
    title: titleRef.current,
    icon,
    content: editorRef.current?.getContent() ?? page.content,
  })

  // A database row and its sub-pages are not in the tree: their targets come from the server's sub-page list.
  const subPages = serverSubPages.data
  const byId = useMemo(() => new Map([...pages, ...(subPages ?? [])].map((item) => [item.id, item])), [pages, subPages])
  // Trashed pages leave the tree and the sub-page list, so anything not in either renders as "Missing page".
  const resolvePage = useCallback((id: string): PageRef | null => {
    const found = byId.get(id)
    return found ? { title: found.title, icon: found.icon, trashed: false, database: found.kind === 'database' } : null
  }, [byId])

  const onOpenPage = useCallback((id: string) => navigate(`/docs/${id}`), [navigate])

  const createSubpage = createPage.mutateAsync
  const onCreateSubpage = useCallback(
    async (kind: PageKind) => {
      try {
        const created = await createSubpage(kind === 'database' ? { parent_id: pageId, kind } : { parent_id: pageId })
        return created.id
      } catch (error) {
        if (!isPaymentRequired(error)) toast.error(kind === 'database' ? 'Could not create the database. Try again.' : 'Could not create the sub-page. Try again.')
        throw error
      }
    },
    [createSubpage, pageId],
  )

  /** Editor image/file uploads: errors are toasted, then rethrown so BlockNote drops the empty block. */
  const uploadFile = useCallback(
    async (file: File) => {
      try {
        return (await uploadPageFileRequest(apiClient, workspaceId, pageId, file)).url
      } catch (error) {
        toast.error(pageUploadErrorMessage(error))
        throw error
      }
    },
    [workspaceId, pageId],
  )

  const importInputRef = useRef<HTMLInputElement>(null)
  const [importing, setImporting] = useState(false)
  /** "Import": a Word, Markdown, HTML or text file becomes blocks of this page; its pictures become page files. */
  const importFile = async (file: File) => {
    if (!editorRef.current) {
      toast.error('The page is still loading. Try again in a moment.')
      return
    }
    setImporting(true)
    try {
      const imported = await readImportFile(file, async (image) => (await uploadPageFileRequest(apiClient, workspaceId, pageId, image)).url)
      // A sync reset during the read can unmount the editor: then nothing was inserted, so keep the title too.
      const editor = editorRef.current
      if (!editor) {
        toast.error('The page reloaded during the import. Import the file again.')
        return
      }
      editor.importDocument(imported)
      if (!titleRef.current.trim()) changeTitle(file.name.replace(/\.[^.]+$/, ''))
    } catch (error) {
      toast.error(error instanceof ImportError ? error.message : 'Could not import the file. Try again.')
    } finally {
      setImporting(false)
    }
  }

  /** Cover uploads show their error inside the cover panel. */
  const uploadCover = useCallback(
    async (file: File) => {
      try {
        return (await uploadPageFileRequest(apiClient, workspaceId, pageId, file)).url
      } catch (error) {
        throw new Error(pageUploadErrorMessage(error), { cause: error })
      }
    },
    [workspaceId, pageId],
  )

  const onPickPage = useCallback(
    () =>
      new Promise<string | null>((resolve) => {
        pickResolver.current?.(null)
        pickResolver.current = resolve
        setLinkKind('page')
      }),
    [],
  )

  /** Picks a database, then links it to this page: a linked view block with views of its own. */
  const onLinkDatabase = useCallback(
    () =>
      new Promise<string | null>((resolve) => {
        pickResolver.current?.(null)
        pickResolver.current = resolve
        setLinkKind('database')
      }).then(async (databaseId) => {
        if (!databaseId) return null
        try {
          const linked = await createLink(workspaceId, databaseId, { host_page_id: pageId })
          return { databaseId, linkId: linked.link.id }
        } catch (error) {
          if (!isPaymentRequired(error)) toast.error('Could not link the database. Try again.')
          return null
        }
      }),
    [workspaceId, pageId],
  )

  const inPeek = peek !== undefined
  const databaseHost = useMemo(() => ({ workspaceId, pageId, locked, peekContainer: peekSlot, inPeek }), [workspaceId, pageId, locked, peekSlot, inPeek])
  const trashPage = useTrashPage(workspaceId).mutate
  /** Deleting an inline database block keeps the database (spec 3.5); the toast offers to trash it too. */
  const onDatabaseBlockRemoved = useCallback(
    (databaseId: string) => {
      toast('The database is still in the page tree', {
        action: {
          label: 'Move to trash',
          onClick: () =>
            void fetchPage(apiClient, workspaceId, databaseId).then(
              (database) => trashPage({ pageId: databaseId, version: database.version }),
              () => toast.error('Could not move the database to the trash.'),
            ),
        },
      })
    },
    [workspaceId, trashPage],
  )

  const closeLinkDialog = (picked: string | null) => {
    pickResolver.current?.(picked)
    pickResolver.current = null
    setLinkKind(null)
  }

  // A row is not in the tree: its path is its database's path, then the database.
  const database = page.database_id ? byId.get(page.database_id) : undefined
  const ancestors = database ? [...ancestorsOf(pages, database.id), database] : ancestorsOf(pages, pageId)
  // The tree summary follows optimistic moves (and sub-pages moved with their root); the detail may lag.
  const space = spaceKey(byId.get(pageId) ?? page)
  const spaceTargets: SpaceKey[] = [...(teamspaces ?? []).map((teamspace) => teamspaceSpace(teamspace.id)), PRIVATE_SPACE]
  const status = saveState.status
  const syncStatus = lost ? 'lost' : isDatabase ? 'live' : collab.state.status
  // Content sync is the headline; failed or conflicting title/icon/cover saves take over the label.
  const statusLabel =
    status === 'error'
      ? 'Save failed'
      : status === 'conflict'
        ? 'Conflict'
        : syncStatus === 'live' && status === 'saving'
          ? 'Saving…'
          : collabStatusLabel({ ...collab.state, status: syncStatus })
  // A healthy sync needs no label. "Live" only repeated the edit time next to it.
  const showStatus = statusLabel !== 'Live'
  const statusTitle =
    syncStatus === 'offline'
      ? 'Your edits are kept in this tab and sync when the connection is back.'
      : undefined
  const displayTitle = title.trim() ? title : 'Untitled'
  const editedBy = lastEdited.edit.userId === selfId ? 'you' : lastEdited.edit.name.trim() || 'someone'
  const editedAt = new Date(lastEdited.edit.at).toISOString()
  const favorite = isFavorite(favoritesQuery.data, pageId)
  const setFavorite = (next: boolean) =>
    toggleFavorite.mutate(
      { pageId, favorite: next, page: { title, icon, kind: page.kind, database_id: page.database_id } },
      { onError: () => toast.error(next ? 'Could not add the page to favorites.' : 'Could not remove the page from favorites.') },
    )
  const favoriteLabel = favorite ? 'Remove from favorites' : 'Add to favorites'
  const mentions = {
    members: membersQuery.data ?? null,
    candidates: pageMentionCandidates(membersQuery.data ?? [], byId.get(pageId) ?? page, selfId),
    privatePage: (byId.get(pageId) ?? page).teamspace_id === null,
  }

  const coverBlock = (
    <>
      {cover.url ? (
        <CoverBanner
          key={`${cover.url}:${cover.position ?? ''}`}
          url={cover.url}
          position={cover.position}
          onChange={changeCover}
          onUpload={uploadCover}
          readOnly={readOnly}
        />
      ) : null}
    </>
  )
  const titleBlock = (
    <>
      {locked ? (
        <div className="mb-2 flex items-center gap-2 text-xs text-muted-foreground" data-lock-badge="">
          <span className="flex min-w-0 items-center gap-1.5 rounded-full bg-muted px-2 py-0.5">
            <Lock className="size-3 shrink-0" aria-hidden="true" />
            <span className="truncate">{page.locked_by ? `Locked by ${page.locked_by.id === selfId ? 'you' : page.locked_by.display_name}` : 'Locked'}</span>
          </span>
          <Button type="button" variant="ghost" size="xs" disabled={setPageLock.isPending} onClick={() => toggleLock(false)}>
            Unlock
          </Button>
        </div>
      ) : null}
      {icon ? (
        <div className="relative z-[2] w-fit data-[cover=true]:mt-[-52px]" data-cover={cover.url ? 'true' : undefined}>
          <Popover open={iconPickerOpen} onOpenChange={setIconPickerOpen}>
            <PopoverTrigger
              render={
                <Button
                  type="button"
                  variant="ghost"
                  className="h-auto cursor-pointer rounded-xl border-0 p-0.5 text-[3.75rem] leading-none font-normal drop-shadow-[0_1px_2px_rgb(0_0_0/0.3)] hover:bg-foreground/[0.02] disabled:opacity-100 dark:hover:bg-foreground/[0.02]"
                  disabled={readOnly}
                  aria-label="Change icon"
                />
              }
            >
              <Emoji value={icon} />
            </PopoverTrigger>
            <PopoverContent align="start" className="w-auto gap-0 p-0">
              <EmojiPicker
                onPick={(emoji) => {
                  changeIcon(emoji)
                  setIconPickerOpen(false)
                }}
                onRemove={() => {
                  changeIcon(null)
                  setIconPickerOpen(false)
                }}
              />
            </PopoverContent>
          </Popover>
        </div>
      ) : null}
      {!readOnly && (!icon || !cover.url) ? (
        <div className="flex gap-2 pt-1.5 pb-2.5" data-print-hide="">
          {!icon ? (
            <Popover open={addIconOpen} onOpenChange={setAddIconOpen}>
              <PopoverTrigger
                render={<Button type="button" variant="ghost" size="sm" className="text-muted-foreground/70 hover:text-foreground" />}
              >
                😀 Add icon
              </PopoverTrigger>
              <PopoverContent align="start" className="w-auto gap-0 p-0">
                <EmojiPicker
                  onPick={(emoji) => {
                    changeIcon(emoji)
                    setAddIconOpen(false)
                  }}
                />
              </PopoverContent>
            </Popover>
          ) : null}
          {!cover.url ? (
            <Button
              type="button"
              variant="ghost"
              size="sm"
              className="text-muted-foreground/70 hover:text-foreground"
              onClick={() => setCoverPanelOpen((open) => !open)}
            >
              🖼️ Add cover
            </Button>
          ) : null}
        </div>
      ) : null}
      {!readOnly && !cover.url && coverPanelOpen ? (
        <div className="mb-3 max-w-[420px] rounded-lg border border-border p-3" data-print-hide="">
          <CoverSourcePanel
            onUpload={uploadCover}
            onPicked={(url) => {
              setCoverPanelOpen(false)
              changeCover({ cover_url: url, cover_position: null })
            }}
          />
        </div>
      ) : null}
      <Input
        className="mb-5 h-auto w-full rounded-none border-0 bg-transparent p-0 text-[1.875rem] leading-[1.25] font-bold text-foreground shadow-none outline-none placeholder:text-muted-foreground/70 focus:outline-none focus-visible:ring-0 md:text-[1.875rem] max-[899px]:mb-3.5 max-[899px]:text-[1.375rem]! dark:bg-transparent"
        value={title}
        readOnly={readOnly}
        autoFocus={peek?.focusTitle}
        maxLength={500}
        placeholder="Untitled"
        aria-label="Page title"
        dir="auto"
        onChange={(e) => changeTitle(e.target.value)}
        onBlur={() => void saver.flush()}
        onKeyDown={(e) => {
          if (e.key === 'Enter') {
            e.preventDefault()
            editorRef.current?.focus()
          }
        }}
      />
    </>
  )

  return (
    <>
      {/* Realtime refreshes may run while the title or editor is focused: remote titles only apply without local
          edits (see the effect above) and content syncs through Yjs, so nothing here is remounted or overwritten. */}
      <Pane data-realtime-safe="" className="max-[899px]:group-data-[view=index]/docs:hidden">
        <div className="flex h-12 shrink-0 items-center gap-2 border-b border-border px-3 max-[899px]:border-b-0">
          {peek ? peek.start : (
            <>
              <Button
                type="button"
                variant="ghost"
                size="icon-sm"
                className="hidden text-muted-foreground/70 max-[899px]:inline-flex"
                aria-label="Back to docs"
                onClick={() => navigate('/docs')}
              >
                <ArrowLeft className="size-4" />
              </Button>
              <nav className="flex min-w-0 items-center gap-1.5 overflow-hidden text-[0.8125rem] text-muted-foreground/70" aria-label="Page path">
                <span className="flex min-w-0 shrink-0 items-center gap-1.5 max-[899px]:hidden" data-space-crumb={space}>
                  <span className="flex max-w-40 min-w-0 items-center gap-1">
                    {space === PRIVATE_SPACE ? <Lock className="size-3.5 shrink-0" aria-hidden="true" /> : null}
                    <span className="truncate">{spaceLabel(space, teamspaces)}</span>
                  </span>
                  <span className="shrink-0">/</span>
                </span>
                {ancestors.map((ancestor) => (
                  <span key={ancestor.id} className="flex min-w-0 items-center gap-1.5 max-[899px]:hidden">
                    <Link
                      className="block min-w-0 truncate rounded-[4px] text-muted-foreground/70 no-underline hover:text-foreground"
                      to={`/docs/${ancestor.id}`}
                    >
                      {pageTitle(ancestor)}
                    </Link>
                    <span className="shrink-0">/</span>
                  </span>
                ))}
                <span className="block min-w-0 shrink truncate font-medium text-foreground" aria-current="page">
                  {displayTitle}
                </span>
              </nav>
            </>
          )}
          <span className="flex-1" />
          <PresenceAvatars people={people} onReveal={(person) => revealCollabCursor(document, person.id)} />
          <span
            className={cn(
              'flex items-center gap-1.5 whitespace-nowrap text-xs text-muted-foreground/70',
              (status === 'error' || status === 'conflict' || syncStatus === 'lost' || syncStatus === 'error') && 'text-destructive',
              !showStatus && 'hidden',
            )}
            role="status"
            aria-live="polite"
            title={statusTitle}
            hidden={!showStatus}
            data-save-status={status}
            data-collab-status={syncStatus}
          >
            {showStatus ? (
              <>
                {status === 'error' || status === 'conflict' ? null : (
                  <span className={cn('size-1.5 shrink-0 rounded-full', STATUS_DOT[syncStatus])} aria-hidden="true" />
                )}
                {statusLabel}
                {status === 'error' ? (
                  <Button type="button" variant="ghost" size="xs" onClick={() => void saver.flush()}>
                    Retry
                  </Button>
                ) : null}
              </>
            ) : null}
          </span>
          {isDatabase ? null : (
            <Tip label="Comments" side="bottom">
              <Button
                type="button"
                variant="ghost"
                size="sm"
                className={cn('gap-1 px-1.5 text-muted-foreground/70', commentsOpen && 'bg-muted text-foreground')}
                aria-label={counts.open > 0 ? `Comments (${counts.open} open)` : 'Comments'}
                aria-pressed={commentsOpen}
                data-comments-toggle=""
                onClick={() => setCommentsOpen((open) => !open)}
              >
                <CommentIcon className="size-4" />
                {counts.open > 0 ? (
                  <span className="min-w-4 rounded-full bg-primary px-1 text-center text-[0.625rem] leading-4 font-semibold text-primary-foreground tabular-nums" data-comments-badge="">
                    {counts.open}
                  </span>
                ) : null}
              </Button>
            </Tip>
          )}
          {peek ? peek.end : (
            <>
              {template ? null : (
                <Tip label={favoriteLabel} side="bottom">
                  <Button
                    type="button"
                    variant="ghost"
                    size="icon-sm"
                    className={cn('text-muted-foreground/70', favorite && 'text-amber-500 hover:text-amber-500 dark:text-amber-400 dark:hover:text-amber-400')}
                    aria-label={favoriteLabel}
                    aria-pressed={favorite}
                    disabled={favoritesQuery.isPending}
                    onClick={() => setFavorite(!favorite)}
                  >
                    <Star className="size-4" weight={favorite ? 'Filled' : 'Outline'} />
                  </Button>
                </Tip>
              )}
              <input
                ref={importInputRef}
                type="file"
                accept={IMPORT_ACCEPT}
                hidden
                onChange={(event) => {
                  const file = event.target.files?.[0]
                  event.target.value = ''
                  if (file) void importFile(file)
                }}
              />
              <DropdownMenu>
                <Tip label="Page options" side="bottom">
                  <DropdownMenuTrigger
                    render={<Button type="button" variant="ghost" size="icon-sm" className="text-muted-foreground/70" aria-label="Page options" />}
                  >
                    <Ellipsis className="size-4" />
                  </DropdownMenuTrigger>
                </Tip>
                <DropdownMenuContent align="end" className="w-auto max-w-64 min-w-44">
                  {onRequestMove && teamspaces ? (
                    <>
                      <DropdownMenuGroup>
                        <DropdownMenuLabel>Move to</DropdownMenuLabel>
                        {spaceTargets.map((target) => (
                          <DropdownMenuItem
                            key={target}
                            disabled={target === space && !page.database_id}
                            onClick={() => onRequestMove(pageId, { kind: 'space', space: target })}
                          >
                            {target === PRIVATE_SPACE ? <Lock className="size-[14px]" /> : <Users className="size-[14px]" />}
                            <span className="min-w-0 flex-1 truncate">{spaceLabel(target, teamspaces)}</span>
                            {target === space ? <Check className="size-[14px] text-muted-foreground" aria-label="Current space" /> : null}
                          </DropdownMenuItem>
                        ))}
                        <DropdownMenuItem onClick={() => setMoveOpen(true)}>
                          <FolderMove className="size-[14px]" />
                          Page or database…
                        </DropdownMenuItem>
                      </DropdownMenuGroup>
                      <DropdownMenuSeparator />
                    </>
                  ) : null}
                  {template ? null : (
                    <DropdownMenuItem onClick={() => setFavorite(!favorite)}>
                      <Star className="size-[14px]" weight={favorite ? 'Filled' : 'Outline'} />
                      {favoriteLabel}
                    </DropdownMenuItem>
                  )}
                  {/* A database page is always full width. */}
                  {isDatabase ? null : (
                    <DropdownMenuCheckboxItem checked={fullWidth} onCheckedChange={toggleFullWidth}>
                      <ArrowSwapHorizontal className="size-[14px]" />
                      Full width
                    </DropdownMenuCheckboxItem>
                  )}
                  <DropdownMenuItem disabled={setPageLock.isPending} onClick={() => toggleLock(!locked)}>
                    {locked ? <Unlock className="size-[14px]" /> : <Lock className="size-[14px]" />}
                    {locked ? 'Unlock page' : 'Lock page'}
                  </DropdownMenuItem>
                  {isDatabase ? null : (
                    <DropdownMenuItem onClick={() => setHistoryOpen(true)}>
                      <History className="size-[14px]" />
                      Version history
                    </DropdownMenuItem>
                  )}
                  {isDatabase ? null : (
                    <DropdownMenuItem disabled={readOnly} onClick={() => void onCreateSubpage('database').then(onOpenPage, () => {})}>
                      <Grid className="size-[14px]" />
                      New database
                    </DropdownMenuItem>
                  )}
                  {pageActions ? (
                    <DropdownMenuItem onClick={() => pageActions.duplicate(pageId, false)}>
                      <Copy className="size-[14px]" />
                      Duplicate
                    </DropdownMenuItem>
                  ) : null}
                  {pageActions && hasChildren ? (
                    <DropdownMenuItem onClick={() => pageActions.duplicate(pageId, true)}>
                      <Copy className="size-[14px]" />
                      Duplicate with sub-pages
                    </DropdownMenuItem>
                  ) : null}
                  {isDatabase ? null : (
                    <DropdownMenuItem disabled={readOnly || importing} onClick={() => importInputRef.current?.click()}>
                      <Upload className="size-[14px]" />
                      Import
                    </DropdownMenuItem>
                  )}
                  <DropdownMenuSub>
                    <DropdownMenuSubTrigger>
                      <Download className="size-[14px]" />
                      Export
                    </DropdownMenuSubTrigger>
                    <DropdownMenuSubContent className="min-w-44">
                      <DropdownMenuItem
                        onClick={() => void downloadPageMarkdown({ workspaceId, pageId, title: displayTitle, includeChildren: false })}
                      >
                        Markdown
                      </DropdownMenuItem>
                      {hasChildren ? (
                        <DropdownMenuItem
                          onClick={() => void downloadPageMarkdown({ workspaceId, pageId, title: displayTitle, includeChildren: true })}
                        >
                          Markdown with sub-pages
                        </DropdownMenuItem>
                      ) : null}
                      <DropdownMenuItem onClick={() => printPage(displayTitle)}>
                        PDF
                      </DropdownMenuItem>
                    </DropdownMenuSubContent>
                  </DropdownMenuSub>
                  <DropdownMenuItem className="text-destructive focus:text-destructive" onClick={() => onRequestTrash(pageId)}>
                    <Trash2 className="size-[14px]" />
                    Move to trash
                  </DropdownMenuItem>
                  <DropdownMenuSeparator />
                  <div className="px-1.5 py-1 text-xs leading-5 text-muted-foreground" title={new Date(lastEdited.edit.at).toLocaleString()}>
                    <p className="truncate" data-last-edited="">
                      Last edited by {editedBy}
                    </p>
                    <p>
                      {dayLabel(editedAt)} at {timeOfDay(editedAt)}
                    </p>
                  </div>
                </DropdownMenuContent>
              </DropdownMenu>
            </>
          )}
        </div>
        {status === 'conflict' ? (
          <div
            role="alert"
            className="flex shrink-0 flex-wrap items-center gap-2 border-b border-border bg-destructive/10 px-3 py-2 text-[0.8125rem] text-foreground"
          >
            <span className="min-w-0 flex-1">The title, icon or cover was changed somewhere else. Your change is not saved.</span>
            <Button type="button" variant="outline" size="sm" onClick={() => void reloadFromServer()}>
              Reload page
            </Button>
            <Button type="button" variant="destructive" size="sm" onClick={overwrite}>
              Overwrite
            </Button>
          </div>
        ) : null}
        {notice ? (
          <div
            role="alert"
            data-sync-notice={notice}
            className="flex shrink-0 flex-wrap items-center gap-2 border-b border-border bg-destructive/10 px-3 py-2 text-[0.8125rem] text-foreground"
          >
            <span className="min-w-0 flex-1">
              {notice === 'too-large'
                ? 'Your latest change is too large to sync. Reload the page to continue from the saved version.'
                : notice === 'protocol'
                  ? 'This page cannot sync with this version of Orbit. Reload the app.'
                  : 'Could not reconnect to this page.'}
            </span>
            <Button
              type="button"
              variant="outline"
              size="sm"
              onClick={() => {
                if (notice === 'protocol') window.location.reload()
                else void reopen()
              }}
            >
              {notice === 'reconnect-failed' ? 'Retry' : notice === 'protocol' ? 'Reload app' : 'Reload page'}
            </Button>
          </div>
        ) : null}
        <div className="relative flex min-h-0 min-w-0 flex-1">
        {isDatabase ? (
          <DatabasePage
            workspaceId={workspaceId}
            databaseId={pageId}
            locked={locked}
            cover={coverBlock}
            title={titleBlock}
          />
        ) : (
          <div
            data-print-root=""
            onMouseDown={(event) => editorRef.current?.selectBlockBeside(event.nativeEvent)}
            // The peek is narrow: room for the editor's block handles (-54px) on both sides.
            className={cn('min-h-0 flex-1 overflow-y-auto px-6 pt-8 pb-24 max-[899px]:px-3 max-[899px]:pt-[18px] max-[899px]:pb-14', peek && 'px-[60px]')}
          >
            {coverBlock}
            <div className={cn('mx-auto', fullWidth ? 'max-w-none px-[30px] max-[899px]:px-0' : 'max-w-[760px]')} data-full-width={fullWidth || undefined}>
              {titleBlock}
              {page.database_id ? <PropertyList workspaceId={workspaceId} databaseId={page.database_id} rowId={pageId} viewId={peek?.viewId} /> : null}
              <div onBlur={() => void saver.flush()}>
                {collab.connection && collab.state.ready ? (
                  <Suspense fallback={editorSpinner}>
                    <PageEditor
                      // A new document (page switch, reset) needs a new editor instance.
                      key={collab.key}
                      ref={editorRef}
                      pageId={pageId}
                      collab={{ provider: collab.connection.provider, fragment: collab.connection.fragment, user: collabUser }}
                      editable={!lost && syncStatus !== 'error' && !readOnly}
                      resolvePage={resolvePage}
                      onOpenPage={onOpenPage}
                      onCreateSubpage={onCreateSubpage}
                      onPickPage={onPickPage}
                      databaseHost={databaseHost}
                      onLinkDatabase={onLinkDatabase}
                      onDatabaseBlockRemoved={onDatabaseBlockRemoved}
                      uploadFile={uploadFile}
                      comments={{
                        workspaceId,
                        pageId,
                        userId: selfId,
                        members: membersQuery.data ?? null,
                        mentionable: mentionableMembers(membersQuery.data ?? [], byId.get(pageId) ?? page, selfId),
                        panel: commentsOpen && commentsList ? { container: commentsList, filter: commentsFilter } : null,
                        showThreadId,
                        onThreadShown: () => setShowThreadId(null),
                        onError: (action) =>
                          toast.error(
                            action === 'create'
                              ? 'Could not add the comment.'
                              : action === 'reply'
                                ? 'Could not send the reply.'
                                : action === 'edit'
                                  ? 'Could not save the comment.'
                                  : action === 'delete'
                                    ? 'Could not delete the comment.'
                                    : 'Could not update the thread.',
                          ),
                      }}
                      mentions={mentions}
                      className="-mx-[54px] min-h-40 max-[899px]:mx-0"
                    />
                  </Suspense>
                ) : (
                  // Never bind an editor to a document before its first sync (it would be empty). Until then, show the
                  // REST content read-only; the live editor replaces it with the same blocks.
                  <div data-testid="editor-preview">
                    <Suspense fallback={editorSpinner}>
                      <PageEditor
                        key={`preview:${collab.key}`}
                        pageId={`preview:${pageId}`}
                        initialContent={page.content}
                        editable={false}
                        resolvePage={resolvePage}
                        onOpenPage={onOpenPage}
                        onCreateSubpage={onCreateSubpage}
                        onPickPage={onPickPage}
                        databaseHost={databaseHost}
                        mentions={mentions}
                        className="-mx-[54px] min-h-40 max-[899px]:mx-0"
                      />
                    </Suspense>
                  </div>
                )}
              </div>
            </div>
          </div>
        )}
        {/* The row peek of a database block in the page, a flex item of this row (as on a database page). */}
        <div ref={setPeekSlot} className="contents" />
        {commentsOpen ? (
          <CommentsPanel
            filter={commentsFilter}
            onFilterChange={setCommentsFilter}
            openCount={counts.open}
            resolvedCount={counts.resolved}
            loading={threadsQuery.isPending}
            listRef={setCommentsList}
            onClose={() => setCommentsOpen(false)}
          />
        ) : null}
        </div>
        {linkKind ? (
          <PageLinkDialog
            pages={linkKind === 'database' ? pages.filter((item) => item.kind === 'database') : pages}
            excludeId={pageId}
            kind={linkKind}
            onPick={(picked) => closeLinkDialog(picked.id)}
            onClose={() => closeLinkDialog(null)}
          />
        ) : null}
        {moveOpen && onRequestMove && teamspaces ? (
          <MoveToDialog
            pages={pages}
            teamspaces={teamspaces}
            moving={page}
            onPick={(destination) => {
              setMoveOpen(false)
              onRequestMove(pageId, destination)
            }}
            onClose={() => setMoveOpen(false)}
          />
        ) : null}
      </Pane>
      {historyOpen ? (
        <PageHistoryPane
          workspaceId={workspaceId}
          pageId={pageId}
          readCurrent={readCurrent}
          resolvePage={resolvePage}
          onOpenPage={onOpenPage}
          onRestore={restoreFromHistory}
          onClose={() => setHistoryOpen(false)}
        />
      ) : null}
    </>
  )
}
