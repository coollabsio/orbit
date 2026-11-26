import type { DriveItem } from '@orbit/api/generated/types.gen'
import { router } from 'expo-router'
import { type ReactNode, useMemo, useState } from 'react'
import { FlatList, View } from 'react-native'

import { pickFiles } from '../tasks/files'
import { itemActions, type ItemAction, itemHref, LIST_TITLES, type ListKind, SETTINGS_HREF, SHARE_HREF } from '../../drive/browse'
import { canEditRole } from '../../drive/driveLib'
import { confirmAction, showError } from '../../hooks/chat'
import {
  useChildren,
  useCreateFolder,
  useDeleteForever,
  useDrives,
  useDriveUploads,
  useEmptyTrash,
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
} from '../../hooks/drive'
import { alpha, useTheme } from '../../theme'
import { EmptyState, ErrorView, HeaderTitle, type IconName, IconButton, LoadingView, PaneHeader, PullRefresh, SafeAreaView, Spinner } from '../../ui'
import { DropdownMenu } from '../../ui/DropdownMenu'
import { ActionSheet, PromptDialog, type PromptRequest, type SheetAction } from '../settings/Dialog'
import { useSheet } from '../tasks/Sheet'
import { FolderPickerSheet } from './FolderPickerSheet'
import { ItemRow } from './ItemRow'
import { UploadBar } from './UploadBar'

export type DriveSource = { kind: 'folder'; driveId: string; folderId?: string } | { kind: 'trash'; driveId: string } | { kind: 'shared' | 'recent' | 'starred' } | { kind: 'search'; q: string }

const EMPTY: Record<ListKind | 'folder', { icon: IconName; title: string; description: string }> = {
  folder: { icon: 'folder', title: 'This folder is empty', description: 'Upload photos or files, or make a new folder.' },
  shared: { icon: 'people', title: 'Nothing shared with you yet', description: 'Files and folders other people share with you show up here.' },
  recent: { icon: 'clock', title: 'No recent files', description: 'Files you open or change show up here.' },
  starred: { icon: 'star', title: 'No starred items', description: 'Star a file or folder to find it here.' },
  search: { icon: 'search', title: 'No results', description: 'Nothing matches that name.' },
  trash: { icon: 'trash', title: 'Trash is empty', description: 'Items you trash stay here for 30 days.' },
}

const noun = (count: number) => (count === 1 ? '1 item' : `${count} items`)

/**
 * The web's `DriveBrowser` at phone size: one folder, a view (Shared with me, Recent, Starred), a search, or a drive's
 * trash, as a list with pull to refresh and paging. A long press (or `…`) on a row opens its actions.
 * `onShare` opens the share screen of an item (default: the `/drive/share/<id>` route).
 */
export function DriveBrowser({
  source,
  title,
  header,
  onShare = (item) => router.push(SHARE_HREF(item.id)),
}: {
  source: DriveSource
  /** Overrides the header title (a folder shows its name, a drive its name). */
  title?: string
  /** Under the header: the search field of the search screen. */
  header?: ReactNode
  onShare?: (item: DriveItem) => void
}) {
  const { colors } = useTheme()
  const kind = source.kind
  const folder = source.kind === 'folder' ? source : null
  const folderId = folder?.folderId ?? null
  const trashSource = source.kind === 'trash' ? source : null
  const driveId = folder?.driveId ?? trashSource?.driveId

  const drives = useDrives()
  const drive = drives.data?.find((candidate) => candidate.id === driveId)
  const open = useItem(folderId ?? undefined)
  const children = useChildren(folder?.driveId, folderId, undefined, Boolean(folder))
  const shared = useSharedWithMe(kind === 'shared')
  const recent = useRecent(kind === 'recent')
  const starred = useStarred(kind === 'starred')
  const search = useSearch(source.kind === 'search' ? source.q : '', kind === 'search')
  const trash = useTrash(trashSource?.driveId, Boolean(trashSource))

  const move = useMove()
  const rename = useRename()
  const star = useStar()
  const trashItems = useTrashItems()
  const restore = useRestore()
  const deleteForever = useDeleteForever()
  const emptyTrash = useEmptyTrash()
  const createFolder = useCreateFolder()
  const { enqueue } = useDriveUploads()

  const [menu, setMenu] = useState<{ title: string; actions: SheetAction[] } | null>(null)
  const [prompt, setPrompt] = useState<PromptRequest | null>(null)
  const [starredIds, setStarredIds] = useState<ReadonlySet<string>>(new Set())
  const picker = useSheet<{ items: DriveItem[]; opened: number }>()

  const listing = (() => {
    const paged = (pages: { items: DriveItem[] }[] | undefined) => (pages ?? []).flatMap((page) => page.items)
    switch (kind) {
      case 'folder':
        return { items: paged(children.data?.pages), subtitles: undefined, state: children }
      case 'shared':
        return { items: paged(shared.data?.pages), subtitles: undefined, state: shared }
      case 'recent':
        return { items: (recent.data?.items ?? []).map((hit) => hit.item), subtitles: hitPaths(recent.data?.items), state: recent }
      case 'starred':
        return { items: (starred.data?.items ?? []).map((hit) => hit.item), subtitles: hitPaths(starred.data?.items), state: starred }
      case 'search':
        return { items: (search.data?.items ?? []).map((hit) => hit.item), subtitles: hitPaths(search.data?.items), state: search }
      default:
        return { items: trash.data?.items ?? [], subtitles: undefined, state: trash }
    }
  })()
  const { items, subtitles, state } = listing
  const paging = 'fetchNextPage' in state ? state : null
  const inTrash = kind === 'trash'
  const rootRole = drive?.role
  const canUpload = Boolean(folder) && canEditRole(folderId ? open.data?.role : rootRole)
  const nameOf = (id: string | undefined) => {
    const named = drives.data?.find((candidate) => candidate.id === id)
    return named ? (named.kind === 'personal' ? 'My Drive' : (named.name ?? 'Shared drive')) : 'Drive'
  }
  const driveTitle = nameOf(driveId)
  const heading = title ?? (folder ? (folderId ? (open.data?.item.name ?? 'Folder') : driveTitle) : trashSource ? `Trash · ${driveTitle}` : kind === 'folder' ? 'Drive' : LIST_TITLES[kind])
  const byId = useMemo(() => new Map(items.map((item) => [item.id, item])), [items])

  const fail = (what: string) => (error: unknown) => showError(what, error)

  const trashOne = (item: DriveItem) => trashItems.mutate([item.id], { onError: fail('Could not move the item to the trash.') })
  // nothing to recover from a failed upload: the server wants it trashed first, then deleted for good
  const removeFailed = (item: DriveItem) => {
    void trashItems
      .mutateAsync([item.id])
      .then(() => deleteForever.mutateAsync(item.id))
      .catch(fail('Could not remove the upload.'))
  }
  const confirmDeleteForever = async (item: DriveItem) => {
    if (await confirmAction(`Delete “${item.name}” forever?`, 'This cannot be undone.', 'Delete forever')) deleteForever.mutate(item.id, { onError: fail('Could not delete the item.') })
  }
  const askRename = (item: DriveItem) =>
    setPrompt({
      title: item.kind === 'folder' ? 'Rename folder' : 'Rename file',
      label: 'Name',
      initial: item.name,
      confirmLabel: 'Rename',
      onSubmit: (name) => rename.mutateAsync({ itemId: item.id, name, version: item.version }),
    })
  const openMove = (item: DriveItem) => picker.open({ items: [item], opened: Date.now() })
  const pick = (parentId: string | null) => {
    const moving = picker.sheet?.items
    picker.close()
    if (!moving?.length) return
    move.mutate({ drive_id: moving[0]!.drive_id, item_ids: moving.map((item) => item.id), parent_id: parentId }, { onError: fail(`Could not move ${noun(moving.length)}.`) })
  }

  const openItem = (item: DriveItem) => {
    if (item.status === 'ready' && !inTrash) router.push(itemHref(item))
  }
  const isStarred = (item: DriveItem) => kind === 'starred' || starredIds.has(item.id)
  const runAction = (action: ItemAction, item: DriveItem): SheetAction => {
    switch (action) {
      case 'open':
        return { label: 'Open', icon: 'arrowUpRight', onPress: () => openItem(item) }
      case 'share':
        return { label: 'Share', icon: 'share', onPress: () => onShare(item) }
      case 'rename':
        return { label: 'Rename', icon: 'edit', onPress: () => askRename(item) }
      case 'move':
        return { label: 'Move', icon: 'folderMove', onPress: () => openMove(item) }
      case 'star': {
        const next = !isStarred(item)
        return {
          label: next ? 'Star' : 'Unstar',
          icon: 'star',
          onPress: () =>
            star.mutate(
              { itemId: item.id, starred: next },
              {
                onSuccess: () => setStarredIds((ids) => new Set(next ? [...ids, item.id] : [...ids].filter((id) => id !== item.id))),
                onError: fail('Could not change the star.'),
              },
            ),
        }
      }
      case 'trash':
        return { label: 'Move to trash', icon: 'trash', destructive: true, onPress: () => trashOne(item) }
      case 'restore':
        return { label: 'Restore', icon: 'undo', onPress: () => restore.mutate(item.id, { onError: fail('Could not restore the item.') }) }
      case 'deleteForever':
        return { label: 'Delete forever', icon: 'trash', destructive: true, onPress: () => void confirmDeleteForever(item) }
      case 'remove':
        return { label: 'Remove', icon: 'trash', destructive: true, onPress: () => removeFailed(item) }
    }
  }
  const openMenu = (item: DriveItem) => {
    const actions = itemActions(item, { inTrash }).map((action) => runAction(action, item))
    if (actions.length > 0) setMenu({ title: item.name, actions })
  }

  const upload = (source: 'photos' | 'files') => {
    if (!folder) return
    pickFiles(source, { original: true }).then((picked) => {
      if (picked.length > 0) enqueue({ driveId: folder.driveId, parentId: folderId }, picked)
    }, fail('Could not pick the files.'))
  }
  const newFolder = () => {
    if (!folder) return
    setPrompt({
      title: 'New folder',
      label: 'Name',
      placeholder: 'Folder name',
      confirmLabel: 'Create',
      onSubmit: (name) => createFolder.mutateAsync({ drive_id: folder.driveId, parent_id: folderId, name }),
    })
  }
  const askEmptyTrash = async () => {
    if (trashSource && (await confirmAction('Empty the trash?', 'Everything in it is deleted forever.', 'Empty trash'))) emptyTrash.mutate(trashSource.driveId, { onError: fail('Could not empty the trash.') })
  }

  const headerActions: SheetAction[] = canUpload
    ? [
        { label: 'New folder', icon: 'folderAdd', onPress: newFolder },
        { label: 'Upload photos', icon: 'gallery', onPress: () => upload('photos') },
        { label: 'Upload files', icon: 'documentUpload', onPress: () => upload('files') },
      ]
    : trashSource && items.length > 0
      ? [{ label: 'Empty trash', icon: 'trash', destructive: true, onPress: () => void askEmptyTrash() }]
      : []
  const muted = alpha(colors.mutedForeground, 0.7)
  const empty = EMPTY[kind]
  const waiting = state.isPending && !(kind === 'search' && source.kind === 'search' && !source.q.trim())

  return (
    <SafeAreaView edges={['left', 'right']} className="flex-1 bg-background">
      <PaneHeader className="min-h-12 px-3">
        <IconButton icon="back" label="Back" color={muted} onPress={() => (router.canGoBack() ? router.back() : router.navigate('/drive'))} />
        <View className="min-w-0 flex-1">
          <HeaderTitle>{heading}</HeaderTitle>
        </View>
        {folder && drive?.kind === 'shared' && !folderId ? <IconButton icon="settings" label="Drive settings" color={muted} onPress={() => router.push(SETTINGS_HREF(drive.id))} /> : null}
        {kind !== 'search' ? <IconButton icon="search" label="Search Drive" color={muted} onPress={() => router.push('/drive/list/search')} /> : null}
        {headerActions.length > 0 ? <DropdownMenu icon={canUpload ? 'plus' : 'more'} label={canUpload ? 'Add to this folder' : 'Trash actions'} color={muted} actions={headerActions} /> : null}
      </PaneHeader>
      {header}
      {waiting ? (
        <LoadingView />
      ) : state.isError ? (
        <ErrorView error={state.error} onRetry={() => void state.refetch()} />
      ) : (
        <FlatList
          data={items}
          keyExtractor={(item) => item.id}
          contentContainerClassName={items.length === 0 ? 'grow' : undefined}
          refreshControl={<PullRefresh onRefresh={() => Promise.all([state.refetch(), ...(folderId ? [open.refetch()] : [])])} />}
          onEndReachedThreshold={0.5}
          onEndReached={() => {
            if (paging?.hasNextPage && !paging.isFetchingNextPage) void paging.fetchNextPage()
          }}
          ListFooterComponent={paging?.isFetchingNextPage ? <View className="py-3"><Spinner /></View> : undefined}
          ListEmptyComponent={<EmptyState icon={empty.icon} title={empty.title} description={empty.description} />}
          renderItem={({ item }) => <ItemRow item={byId.get(item.id) ?? item} subtitle={subtitles?.get(item.id)} starred={isStarred(item)} openable={!inTrash} onOpen={openItem} onMenu={openMenu} />}
        />
      )}
      <UploadBar />
      <ActionSheet visible={menu !== null} title={menu?.title} actions={menu?.actions ?? []} onClose={() => setMenu(null)} />
      <PromptDialog request={prompt} onClose={() => setPrompt(null)} />
      {picker.sheet ? (
        <FolderPickerSheet
          visible={picker.visible}
          title={`Move ${noun(picker.sheet.items.length)}`}
          confirmLabel="Move here"
          driveId={picker.sheet.items[0]!.drive_id}
          driveName={nameOf(picker.sheet.items[0]!.drive_id)}
          exclude={new Set(picker.sheet.items.map((item) => item.id))}
          opened={picker.sheet.opened}
          onPick={pick}
          onClose={picker.close}
        />
      ) : null}
    </SafeAreaView>
  )
}

/** A search hit, Recent or Starred row shows the folder it is in. */
function hitPaths(hits: { item: DriveItem; path: { name: string }[] }[] | undefined): Map<string, string> | undefined {
  if (!hits) return undefined
  return new Map(hits.flatMap((hit) => (hit.path.length > 0 ? [[hit.item.id, hit.path.map((crumb) => crumb.name).join(' / ')] as const] : [])))
}
