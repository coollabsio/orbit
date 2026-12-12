import { useEffect, useMemo, useRef, useState, type ChangeEvent, type DragEvent, type KeyboardEvent } from 'react'
import { useLocation, useNavigate } from 'react-router'
import { toast } from 'sonner'
import { Add as Plus, Clock, Folder, Grid, Menu, People, SearchNormal, Setting2 as Settings, Star, Trash } from 'reicon-react'
import type { DriveItem } from '@orbit/api/generated/types.gen'
import { confirmAction } from '@/components/common/confirmAction'
import { EmptyState } from '@/components/common/EmptyState'
import { PaneHeader, PaneTitle } from '@/components/common/Pane'
import { Tip } from '@/components/common/Tip'
import { Button } from '@/components/ui/button'
import { DropdownMenu, DropdownMenuContent, DropdownMenuItem, DropdownMenuSeparator, DropdownMenuTrigger } from '@/components/ui/dropdown-menu'
import { Input } from '@/components/ui/input'
import { Spinner } from '@/components/ui/spinner'
import { useMembers } from '@/features/workspaces/api'
import { useWorkspace } from '@/features/workspaces/workspaceContext'
import { loadFailed } from '@/lib/connection'
import { useEmptyTrash, useDrives } from '../api/drives'
import {
  DEFAULT_SORT,
  useChildren,
  useCopy,
  useDeleteForever,
  useItem,
  useMove,
  useRecent,
  useRename,
  useRestore,
  useSearch,
  useSharedWithMe,
  useStar,
  useStarred,
  useTrash,
  useTrashItems,
  type DriveSort,
  type DriveSortKey,
} from '../api/items'
import { canEditRole, driveLabel, itemPath, ownerName, withFile } from '../driveLib'
import { Breadcrumbs } from './Breadcrumbs'
import { enqueue } from '../uploadQueue'
import { DetailsPanel } from './DetailsPanel'
import { DriveGrid } from './DriveGrid'
import { DriveList, type BrowserRow, type BrowserViewProps, type DropTarget, type SelectEvent } from './DriveList'
import { FolderPicker } from './FolderPicker'
import type { ItemHandlers } from './ItemMenu'
import { NewFolderModal } from './NewFolderModal'

export type DriveSource =
  | { kind: 'folder'; driveId: string; folderId?: string }
  | { kind: 'shared' | 'recent' | 'starred' }
  | { kind: 'trash'; driveId: string }

export interface DriveBrowserProps {
  source: DriveSource
  /** Replaces the default for files dropped from the OS on the open folder or on a folder row: the upload queue. */
  onDropFiles?: (files: (File | FileSystemEntry)[], target: DropTarget) => void
  /** Opens the share dialog of an item. */
  onShare?: (item: DriveItem) => void
  /** Opens the settings of the open shared drive; the header shows a button for it. */
  onSettings?: (driveId: string) => void
}

const VIEW_KEY = 'orbit.drive.view'
type ViewMode = 'list' | 'grid'

function readViewMode(): ViewMode {
  try {
    return globalThis.localStorage?.getItem(VIEW_KEY) === 'grid' ? 'grid' : 'list'
  } catch {
    return 'list'
  }
}

const TITLES = { shared: 'Shared with me', recent: 'Recent', starred: 'Starred', search: 'Search', trash: 'Trash' } as const

const EMPTY = {
  folder: { icon: Folder, title: 'This folder is empty', description: 'Drop files here to add them.' },
  shared: { icon: People, title: 'Nothing shared with you yet', description: 'Files and folders other people share with you show up here.' },
  recent: { icon: Clock, title: 'No recent files', description: 'Files you open or change show up here.' },
  starred: { icon: Star, title: 'No starred items', description: 'Star a file or folder to find it here.' },
  search: { icon: SearchNormal, title: 'No results', description: 'Nothing matches that name.' },
  trash: { icon: Trash, title: 'Trash is empty', description: 'Items you trash stay here for 30 days.' },
} as const

/** What an OS drop holds: file system entries when the browser gives them (so folders work), else plain files. */
function droppedSources(data: DataTransfer): (File | FileSystemEntry)[] {
  // The entries must be read before the first await: the browser empties the drop afterwards.
  const entries = [...(data.items ?? [])].map((item) => (item.kind === 'file' ? item.webkitGetAsEntry?.() : null))
  if (entries.length > 0 && entries.every(Boolean)) return entries as FileSystemEntry[]
  return [...data.files]
}

const message = (error: unknown) => (error instanceof Error && error.message ? error.message : 'Something went wrong.')
const noun = (count: number) => (count === 1 ? '1 item' : `${count} items`)

/** `null` keeps the order of the server. */
function sortRows(rows: BrowserRow[], order: DriveSort | null): BrowserRow[] {
  if (!order) return rows
  const { sort, desc } = order
  const key = (row: BrowserRow) => (sort === 'name' ? row.item.name.toLowerCase() : sort === 'size' ? row.item.byte_size : Date.parse(row.item.updated_at))
  const sorted = [...rows].sort((a, b) => {
    if (a.item.kind !== b.item.kind) return a.item.kind === 'folder' ? -1 : 1
    const x = key(a)
    const y = key(b)
    return x < y ? -1 : x > y ? 1 : 0
  })
  if (!desc) return sorted
  // Folders stay first when the order is reversed.
  return [...sorted.filter((row) => row.item.kind === 'folder').reverse(), ...sorted.filter((row) => row.item.kind !== 'folder').reverse()]
}

type Picker = { mode: 'move' | 'copy'; items: DriveItem[] }

/**
 * Drive's file browser: one folder, a view (Shared, Recent, Starred) or a drive's trash, and the search over them, as a
 * table or a grid. It owns the selection, the menus, rename, move and the drag gestures.
 */
export function DriveBrowser({ source, onDropFiles, onShare, onSettings }: DriveBrowserProps) {
  const { workspace } = useWorkspace()
  const workspaceId = workspace.id
  const navigate = useNavigate()
  const location = useLocation()
  const [text, setText] = useState('')
  const [query, setQuery] = useState('')
  useEffect(() => {
    const timer = setTimeout(() => setQuery(text.trim()), 250)
    return () => clearTimeout(timer)
  }, [text])
  const kind = query ? 'search' : source.kind
  const [mode, setMode] = useState<ViewMode>(readViewMode)
  // `null` until a column is clicked: Recent then keeps the server's order (latest activity first).
  const [chosenSort, setSort] = useState<DriveSort | null>(null)
  const [selected, setSelected] = useState<ReadonlySet<string>>(new Set())
  const anchor = useRef<string | null>(null)
  const [renamingId, setRenamingId] = useState<string | null>(null)
  const [picker, setPicker] = useState<Picker | null>(null)
  const [details, setDetails] = useState<DriveItem | null>(null)
  const [newFolder, setNewFolder] = useState(false)
  const [starredIds, setStarredIds] = useState<ReadonlySet<string>>(new Set())
  const drag = useRef<{ ids: string[]; driveId: string } | null>(null)
  const [overKey, setOverKey] = useState<string | null>(null)

  const sort = chosenSort ?? (kind === 'recent' ? null : DEFAULT_SORT)
  const folder = source.kind === 'folder' && !query ? source : null
  // The breadcrumb stays while a search runs inside a folder.
  const crumbSource = source.kind === 'folder' ? source : null
  const trashSource = source.kind === 'trash' && !query ? source : null
  const folderId = folder?.folderId ?? null

  const drives = useDrives(workspaceId)
  const members = useMembers(workspaceId)
  const openFolder = useItem(workspaceId, crumbSource?.folderId)
  const children = useChildren(workspaceId, folder?.driveId, folderId, sort ?? DEFAULT_SORT, Boolean(folder))
  const shared = useSharedWithMe(workspaceId, kind === 'shared')
  const recent = useRecent(workspaceId, kind === 'recent')
  const starred = useStarred(workspaceId, kind === 'starred')
  const search = useSearch(workspaceId, query, kind === 'search')
  const trash = useTrash(workspaceId, trashSource?.driveId, Boolean(trashSource))

  const move = useMove(workspaceId)
  const copy = useCopy(workspaceId)
  const rename = useRename(workspaceId)
  const star = useStar(workspaceId)
  const trashItems = useTrashItems(workspaceId)
  const restore = useRestore(workspaceId)
  const deleteForever = useDeleteForever(workspaceId)
  const emptyTrash = useEmptyTrash(workspaceId)

  const listing = useMemo(() => {
    const paged = (pages: { items: DriveItem[] }[] | undefined): BrowserRow[] => (pages ?? []).flatMap((page) => page.items).map((item) => ({ item, path: [] }))
    switch (kind) {
      case 'folder':
        return { rows: paged(children.data?.pages), state: children }
      case 'shared':
        return { rows: sortRows(paged(shared.data?.pages), sort), state: shared }
      case 'recent':
        return { rows: sortRows(recent.data?.items ?? [], sort), state: recent }
      case 'starred':
        return { rows: sortRows(starred.data?.items ?? [], sort), state: starred }
      case 'search':
        return { rows: sortRows(search.data?.items ?? [], sort), state: search }
      default:
        return { rows: sortRows(paged(trash.data ? [trash.data] : undefined), sort), state: trash }
    }
  }, [kind, children, shared, recent, starred, search, trash, sort])
  const { rows, state } = listing
  const hasNext = 'hasNextPage' in state && state.hasNextPage
  const fetchingNext = 'isFetchingNextPage' in state && state.isFetchingNextPage

  const driveById = useMemo(() => new Map((drives.data ?? []).map((drive) => [drive.id, drive])), [drives.data])
  const driveName = (driveId: string) => driveLabel(drives.data, driveId)
  const ownerOf = (item: DriveItem) => ownerName(drives.data, members.data, item)

  const inTrash = kind === 'trash'
  const itemsById = useMemo(() => new Map(rows.map((row) => [row.item.id, row.item])), [rows])
  const targetsOf = (item: DriveItem): DriveItem[] => (selected.has(item.id) && selected.size > 1 ? [...selected].flatMap((id) => itemsById.get(id) ?? []) : [item])

  const select = (item: DriveItem, event: SelectEvent) => {
    if (event.shiftKey && anchor.current) {
      const from = rows.findIndex((row) => row.item.id === anchor.current)
      const to = rows.findIndex((row) => row.item.id === item.id)
      if (from >= 0 && to >= 0) {
        const [a, b] = from < to ? [from, to] : [to, from]
        setSelected(new Set(rows.slice(a, b + 1).map((row) => row.item.id)))
        return
      }
    }
    anchor.current = item.id
    if (event.metaKey || event.ctrlKey) {
      const next = new Set(selected)
      if (next.has(item.id)) next.delete(item.id)
      else next.add(item.id)
      setSelected(next)
    } else setSelected(new Set([item.id]))
  }

  const open = (item: DriveItem) => {
    if (item.status !== 'ready' || inTrash) return
    if (item.kind === 'folder') {
      void navigate(itemPath(item))
      return
    }
    // The viewer opens over this page and goes through the files of this list, in its order.
    const siblings = rows.map((row) => row.item).filter((row) => row.kind === 'file' && row.status === 'ready')
    void navigate({ pathname: location.pathname, search: withFile(location.search, item.id) }, { state: { fromBrowser: true, siblings } })
  }

  const trashTargets = (items: DriveItem[]) => {
    const ids = items.filter((item) => canEditRole(item.role) || item.status === 'failed').map((item) => item.id)
    if (ids.length === 0) return
    trashItems.mutate(ids, {
      onSuccess: () => {
        setSelected(new Set())
        toast.success(`Moved ${noun(ids.length)} to trash`, { action: { label: 'Undo', onClick: () => ids.forEach((id) => restore.mutate(id)) } })
      },
      onError: (error) => toast.error(message(error)),
    })
  }

  const handlers: ItemHandlers = {
    onOpen: open,
    onRename: (item) => setRenamingId(item.id),
    onMove: (item) => setPicker({ mode: 'move', items: targetsOf(item) }),
    onCopy: (item) => setPicker({ mode: 'copy', items: targetsOf(item) }),
    onStar: (item, next) =>
      star.mutate(
        { itemId: item.id, starred: next },
        {
          onSuccess: () => setStarredIds((ids) => new Set(next ? [...ids, item.id] : [...ids].filter((id) => id !== item.id))),
          onError: (error) => toast.error(message(error)),
        },
      ),
    onShare: (item) => onShare?.(item),
    onDetails: setDetails,
    onTrash: (item) => trashTargets(targetsOf(item)),
    // Nothing to recover from a failed upload: the server wants it trashed first, then deleted for good.
    onRemove: (item) => {
      trashItems.mutateAsync([item.id]).then(() => deleteForever.mutateAsync(item.id)).catch((error: unknown) => toast.error(message(error)))
    },
    onRestore: (item) => {
      for (const target of targetsOf(item)) restore.mutate(target.id, { onError: (error) => toast.error(message(error)) })
    },
    onDeleteForever: async (item) => {
      const targets = targetsOf(item)
      const confirmed = await confirmAction({
        title: targets.length === 1 ? `Delete “${item.name}” forever?` : `Delete ${noun(targets.length)} forever?`,
        description: 'This cannot be undone.',
        confirmLabel: 'Delete forever',
        danger: true,
      })
      if (!confirmed) return
      for (const target of targets) deleteForever.mutate(target.id, { onError: (error) => toast.error(message(error)) })
    },
  }

  const submitRename = (item: DriveItem, name: string) => {
    setRenamingId(null)
    rename.mutate({ itemId: item.id, name, version: item.version }, { onError: (error) => toast.error(message(error)) })
  }

  const pick = (parentId: string | null) => {
    if (!picker) return
    const { mode: action, items } = picker
    setPicker(null)
    const driveId = items[0]!.drive_id
    if (action === 'move') {
      move.mutate(
        { drive_id: driveId, item_ids: items.map((item) => item.id), parent_id: parentId },
        { onSuccess: () => toast.success(`Moved ${noun(items.length)}`), onError: (error) => toast.error(message(error)) },
      )
    } else {
      for (const item of items) copy.mutate({ itemId: item.id, drive_id: driveId, parent_id: parentId }, { onError: (error) => toast.error(message(error)) })
    }
  }

  // Drag and drop: rows are the sources; folder rows, breadcrumbs and the open folder are the targets.
  const dragProps: BrowserViewProps['dragProps'] = (item) => ({
    draggable: !inTrash && item.status === 'ready' && canEditRole(item.role) && renamingId !== item.id,
    onDragStart: (event: DragEvent) => {
      const ids = selected.has(item.id) ? [...selected] : [item.id]
      if (!selected.has(item.id)) setSelected(new Set(ids))
      drag.current = { ids, driveId: item.drive_id }
      event.dataTransfer.effectAllowed = 'move'
      event.dataTransfer.setData('application/x-orbit-drive', JSON.stringify(ids))
    },
    onDragEnd: () => {
      drag.current = null
      setOverKey(null)
    },
  })

  // In a folder the folder's own role counts: it can come from a share, in a drive the caller is not in.
  const canUpload = canEditRole(folder?.folderId ? openFolder.data?.role : driveById.get(folder?.driveId ?? '')?.role)
  const upload = (sources: (File | FileSystemEntry)[], target: DropTarget) => {
    enqueue(workspaceId, target, sources).catch((error) => toast.error(message(error)))
  }
  const filesInput = useRef<HTMLInputElement>(null)
  const folderInput = useRef<HTMLInputElement>(null)
  const picked = (event: ChangeEvent<HTMLInputElement>) => {
    const files = [...(event.target.files ?? [])]
    event.target.value = ''
    if (folder && files.length > 0) upload(files, { driveId: folder.driveId, parentId: folderId })
  }

  const makeDrop = (target: DropTarget, highlight: boolean): ReturnType<BrowserViewProps['dropProps']> => {
    const key = target.parentId ?? 'root'
    const accepts = (event: DragEvent) => {
      if (event.dataTransfer.types.includes('Files')) return Boolean(onDropFiles) || (Boolean(target.driveId) && canUpload)
      const dragged = drag.current
      return Boolean(dragged) && dragged!.driveId === target.driveId && target.parentId !== folderId && !(target.parentId && dragged!.ids.includes(target.parentId))
    }
    return {
      onDragOver: (event) => {
        if (!accepts(event)) return
        event.preventDefault()
        event.stopPropagation()
        if (highlight) setOverKey(key)
      },
      onDragLeave: (event) => {
        if (!event.currentTarget.contains(event.relatedTarget as Node | null)) setOverKey((current) => (current === key ? null : current))
      },
      onDrop: (event) => {
        if (!accepts(event)) return
        event.preventDefault()
        event.stopPropagation()
        setOverKey(null)
        const files = droppedSources(event.dataTransfer)
        if (files.length > 0) {
          if (onDropFiles) onDropFiles(files, target)
          else upload(files, target)
          return
        }
        const dragged = drag.current
        drag.current = null
        if (!dragged) return
        move.mutate(
          { drive_id: target.driveId, item_ids: dragged.ids, parent_id: target.parentId },
          { onSuccess: () => toast.success(`Moved ${noun(dragged.ids.length)}`), onError: (error) => toast.error(message(error)) },
        )
      },
    }
  }
  const dropProps: BrowserViewProps['dropProps'] = (target) => makeDrop(target ?? { driveId: folder?.driveId ?? '', parentId: folderId }, true)
  const containerDrop = folder ? makeDrop({ driveId: folder.driveId, parentId: folderId }, false) : {}

  const onKeyDown = (event: KeyboardEvent) => {
    const target = event.target as HTMLElement
    // Menus are portaled, but React bubbles their keys through the region: only keys on the list itself count.
    if (!event.currentTarget.contains(target) || target.closest('[role=menu], input, textarea')) return
    if ((event.key === 'Enter' || event.key === 'Delete') && target.closest('button, a, [contenteditable]')) return
    const ids = rows.map((row) => row.item.id)
    if (event.key === 'Escape') setSelected(new Set())
    else if ((event.metaKey || event.ctrlKey) && event.key.toLowerCase() === 'a') {
      event.preventDefault()
      setSelected(new Set(ids))
    } else if (event.key === 'Delete' && !inTrash && selected.size > 0) {
      event.preventDefault()
      trashTargets([...selected].flatMap((id) => itemsById.get(id) ?? []))
    } else if (event.key === 'Enter' && selected.size === 1) {
      const item = itemsById.get([...selected][0]!)
      if (item) open(item)
    } else if ((event.key === 'ArrowDown' || event.key === 'ArrowUp') && ids.length > 0) {
      event.preventDefault()
      const at = anchor.current ? ids.indexOf(anchor.current) : -1
      const next = ids[Math.min(ids.length - 1, Math.max(0, at + (event.key === 'ArrowDown' ? 1 : -1)))]!
      anchor.current = next
      setSelected(new Set([next]))
      const region = event.currentTarget
      requestAnimationFrame(() => region.querySelector<HTMLElement>(`[data-item-id="${next}"]`)?.focus())
    }
  }

  const onSort = (key: DriveSortKey) => setSort(sort?.sort === key ? { sort: key, desc: !sort.desc } : { sort: key, desc: false })
  const changeMode = (next: ViewMode) => {
    setMode(next)
    try {
      globalThis.localStorage?.setItem(VIEW_KEY, next)
    } catch {
      // Private mode or blocked storage: the choice just is not remembered.
    }
  }

  const crumbDrive = crumbSource ? driveById.get(crumbSource.driveId) : undefined
  // A folder shared from a drive the caller is not in: there is no drive root to go to.
  const crumbRoot = crumbDrive?.kind === 'personal' ? '/drive' : drives.data && !crumbDrive ? '/drive/shared' : `/drive/${crumbSource?.driveId}`
  const crumbs = openFolder.data ? [...openFolder.data.path, { id: openFolder.data.item.id, name: openFolder.data.item.name }] : []
  const title = kind === 'folder' ? 'Files' : TITLES[kind]
  const viewProps: BrowserViewProps = {
    rows,
    selected,
    sort,
    onSort,
    ownerOf,
    menuCtx: (item) => ({ workspaceId, inTrash, starred: kind === 'starred' || starredIds.has(item.id), sameDrive: new Set(targetsOf(item).map((target) => target.drive_id)).size <= 1 }),
    handlers,
    onSelect: select,
    onContextSelect: (item) => {
      if (!selected.has(item.id)) {
        anchor.current = item.id
        setSelected(new Set([item.id]))
      }
    },
    onOpen: open,
    renamingId,
    onRenameSubmit: submitRename,
    onRenameCancel: () => setRenamingId(null),
    dragProps,
    dropProps,
    overKey,
  }
  const empty = EMPTY[kind]

  return (
    <>
      <PaneHeader>
        {crumbSource ? (
          <div className="flex min-w-0 flex-1 items-center gap-2">
            <Breadcrumbs driveId={crumbSource.driveId} driveName={driveName(crumbSource.driveId)} path={crumbs} rootTo={crumbRoot} dropProps={dropProps} overKey={overKey} />
            {query ? <span className="shrink-0 text-xs text-muted-foreground">Search results</span> : null}
          </div>
        ) : (
          <PaneTitle render={<h1 />} className="flex-1">
            {trashSource ? `Trash · ${driveName(trashSource.driveId)}` : title}
          </PaneTitle>
        )}
        {trashSource && rows.length > 0 ? (
          <Button
            type="button"
            variant="outline"
            size="sm"
            onClick={async () => {
              const confirmed = await confirmAction({ title: 'Empty the trash?', description: 'Everything in it is deleted forever.', confirmLabel: 'Empty trash', danger: true })
              if (confirmed) emptyTrash.mutate(trashSource.driveId, { onError: (error) => toast.error(message(error)) })
            }}
          >
            Empty trash
          </Button>
        ) : null}
        {folder && canUpload ? (
          <>
            <input ref={filesInput} type="file" multiple hidden aria-label="Choose files" onChange={picked} />
            <input ref={folderInput} type="file" multiple hidden aria-label="Choose a folder" onChange={picked} {...{ webkitdirectory: '' }} />
            <DropdownMenu>
              <DropdownMenuTrigger render={<Button type="button" size="sm" />}>
                <Plus /> New
              </DropdownMenuTrigger>
              <DropdownMenuContent align="end" className="w-auto min-w-40">
                <DropdownMenuItem onClick={() => setNewFolder(true)}>New folder</DropdownMenuItem>
                <DropdownMenuSeparator />
                <DropdownMenuItem onClick={() => filesInput.current?.click()}>Upload files</DropdownMenuItem>
                <DropdownMenuItem onClick={() => folderInput.current?.click()}>Upload folder</DropdownMenuItem>
              </DropdownMenuContent>
            </DropdownMenu>
          </>
        ) : null}
        {crumbSource && onSettings && crumbDrive?.kind === 'shared' ? (
          <Tip label="Drive settings">
            <Button type="button" variant="ghost" size="icon-xs" aria-label="Drive settings" onClick={() => onSettings(crumbSource.driveId)}>
              <Settings />
            </Button>
          </Tip>
        ) : null}
        <div className="relative w-44 sm:w-56">
          <SearchNormal className="pointer-events-none absolute left-2 top-1/2 size-3.5 -translate-y-1/2 text-muted-foreground" />
          <Input type="search" aria-label="Search Drive" placeholder="Search Drive" className="h-7 pl-7" value={text} onChange={(event) => setText(event.target.value)} />
        </div>
        <div role="group" aria-label="View" className="flex items-center gap-0.5">
          <Tip label="List">
            <Button type="button" variant={mode === 'list' ? 'secondary' : 'ghost'} size="icon-xs" aria-label="List view" aria-pressed={mode === 'list'} onClick={() => changeMode('list')}>
              <Menu />
            </Button>
          </Tip>
          <Tip label="Grid">
            <Button type="button" variant={mode === 'grid' ? 'secondary' : 'ghost'} size="icon-xs" aria-label="Grid view" aria-pressed={mode === 'grid'} onClick={() => changeMode('grid')}>
              <Grid />
            </Button>
          </Tip>
        </div>
      </PaneHeader>
      <div className="relative flex min-h-0 flex-1">
        <div
          tabIndex={0}
          role="region"
          aria-label="Files"
          className="min-h-0 min-w-0 flex-1 overflow-y-auto outline-none"
          onKeyDown={onKeyDown}
          onClick={(event) => {
            // Menus are portaled, but React bubbles their clicks through the region: they are not a click on its background.
            const target = event.target as HTMLElement
            if (event.currentTarget.contains(target) && !target.closest('[data-item-id]')) setSelected(new Set())
          }}
          {...containerDrop}
        >
          {state.isPending ? (
            <Spinner className="m-auto mt-24 text-muted-foreground" />
          ) : loadFailed(state) ? (
            <EmptyState icon={empty.icon} title="Could not load the files" description={message(state.error)} />
          ) : rows.length === 0 ? (
            <EmptyState icon={empty.icon} title={empty.title} description={empty.description} />
          ) : mode === 'grid' ? (
            <DriveGrid {...viewProps} />
          ) : (
            <DriveList {...viewProps} />
          )}
          {hasNext ? (
            <div className="flex justify-center p-3">
              <Button type="button" variant="outline" size="sm" disabled={fetchingNext} onClick={() => void ('fetchNextPage' in state && state.fetchNextPage())}>
                Load more
              </Button>
            </div>
          ) : null}
        </div>
        {details ? <DetailsPanel item={details} ownerName={ownerOf(details)} driveName={driveName(details.drive_id)} onClose={() => setDetails(null)} /> : null}
      </div>
      {newFolder && folder ? <NewFolderModal driveId={folder.driveId} parentId={folderId} onClose={() => setNewFolder(false)} /> : null}
      {picker ? (
        <FolderPicker
          title={picker.mode === 'move' ? `Move ${noun(picker.items.length)}` : `Copy ${noun(picker.items.length)}`}
          confirmLabel={picker.mode === 'move' ? 'Move here' : 'Copy here'}
          driveId={picker.items[0]!.drive_id}
          driveName={driveName(picker.items[0]!.drive_id)}
          exclude={new Set(picker.items.map((item) => item.id))}
          onPick={pick}
          onClose={() => setPicker(null)}
        />
      ) : null}
    </>
  )
}
