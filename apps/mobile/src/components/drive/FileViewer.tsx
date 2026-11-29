import { router } from 'expo-router'
import { useEffect, useMemo, useState } from 'react'
import { ScrollView, View } from 'react-native'

import type { DriveItem } from '@orbit/api/generated/types.gen'

import { FILE_SHARE_HREF, itemHref } from '../../drive/browse'
import { formatBytes, viewerKind } from '../../drive/driveLib'
import { fullDate } from '../../data/format'
import { useChildren, useDrives, useItem, useRecordView } from '../../hooks/drive'
import { useMembers } from '../../queries'
import { alpha, useTheme } from '../../theme'
import { Button, EmptyState, ErrorView, HeaderTitle, IconButton, LoadingView, PaneHeader, SafeAreaView, Text } from '../../ui'
import { Sheet } from '../tasks/Sheet'
import { AudioBody, ImageBody, NoPreview, PdfBody, TextBody, useDownload, VideoBody } from './viewers'

const isReadyFile = (item: DriveItem) => item.kind === 'file' && item.status === 'ready'

const close = () => (router.canGoBack() ? router.back() : router.navigate('/drive'))

/**
 * One Drive file (the web's `DriveFileOverlay` and `FileViewer`), in a full-screen modal over the list: a body for its kind, and the name, previous and next
 * file, Share and Details above it. A file that is processing or failed shows its status; a media file that fails to
 * load falls back to its details and Download. Markdown shows as plain text on mobile.
 */
export function FileViewer({ itemId }: { itemId: string }) {
  const { colors } = useTheme()
  const muted = alpha(colors.mutedForeground, 0.7)
  const view = useItem(itemId)
  const item = view.data?.item
  const recordView = useRecordView()
  const [details, setDetails] = useState(false)

  // Once per open of a ready file (Recent), not once per render.
  useEffect(() => {
    if (item?.kind === 'file' && item.status === 'ready') void recordView(item.id)
    // eslint-disable-next-line react-hooks/exhaustive-deps
  }, [item?.id, item?.kind, item?.status])

  const siblingsQuery = useChildren(item?.drive_id, item?.parent_id ?? null, undefined, Boolean(item) && item?.kind === 'file')
  const siblings = useMemo(() => (siblingsQuery.data?.pages.flatMap((page) => page.items) ?? []).filter(isReadyFile), [siblingsQuery.data])
  const index = item ? siblings.findIndex((sibling) => sibling.id === item.id) : -1
  const previous = index > 0 ? siblings[index - 1] : undefined
  const next = index >= 0 ? siblings[index + 1] : undefined

  const header = (
    <PaneHeader className="min-h-12 px-3">
      <IconButton icon="close" label="Close" color={muted} onPress={close} />
      <HeaderTitle>{item?.name ?? 'File'}</HeaderTitle>
      {item && siblings.length > 1 ? (
        <View className="ml-auto flex-row items-center">
          <IconButton icon="arrowLeft2" label="Previous file" color={muted} disabled={!previous} onPress={previous ? () => router.replace(itemHref(previous) as never) : undefined} />
          <IconButton icon="arrowRight2" label="Next file" color={muted} disabled={!next} onPress={next ? () => router.replace(itemHref(next) as never) : undefined} />
        </View>
      ) : null}
      {item?.status === 'ready' ? (
        <View className={`${siblings.length > 1 ? '' : 'ml-auto'} flex-row items-center`}>
          <IconButton icon="share" label="Share" color={muted} onPress={() => router.push(FILE_SHARE_HREF(item.id) as never)} />
          <IconButton icon="infoCircle" label="Details" color={muted} onPress={() => setDetails(true)} />
        </View>
      ) : null}
    </PaneHeader>
  )

  if (view.isPending) {
    return (
      <SafeAreaView edges={['top', 'bottom', 'left', 'right']} className="flex-1 bg-background">
        {header}
        <LoadingView />
      </SafeAreaView>
    )
  }
  if (view.isError || !item) {
    return (
      <SafeAreaView edges={['top', 'bottom', 'left', 'right']} className="flex-1 bg-background">
        {header}
        <ErrorView error={view.error} onRetry={() => void view.refetch()} />
      </SafeAreaView>
    )
  }

  let body
  if (item.kind === 'folder') body = <EmptyState icon="folder" title="This is a folder" action={<Button label="Open folder" variant="outline" onPress={() => router.dismissTo(itemHref(item) as never)} />} />
  else if (item.status === 'processing') body = <EmptyState icon="document" title="File not ready" description="The upload has not finished." />
  else if (item.status !== 'ready') body = <EmptyState icon="document" title="Upload failed" description="This file could not be stored. Remove it from the folder and upload it again." />
  else {
    const kind = viewerKind(item.media_type, item.name)
    // `key` restarts a viewer (its player, fetch, WebView) when the previous or next file replaces this one
    if (kind === 'image') body = <ImageBody key={item.id} item={item} />
    else if (kind === 'video') body = <VideoBody key={item.id} item={item} />
    else if (kind === 'audio') body = <AudioBody key={item.id} item={item} />
    else if (kind === 'pdf') body = <PdfBody key={item.id} item={item} />
    else if (kind === 'text' || kind === 'markdown') body = <TextBody key={item.id} item={item} />
    else body = <NoPreview item={item} />
  }

  return (
    <SafeAreaView edges={['top', 'bottom', 'left', 'right']} className="flex-1 bg-background">
      {header}
      <View className="flex-1">{body}</View>
      <Details item={item} visible={details} onClose={() => setDetails(false)} />
    </SafeAreaView>
  )
}

/** The web's `DetailsPanel` as a sheet, with Download. */
function Details({ item, visible, onClose }: { item: DriveItem; visible: boolean; onClose: () => void }) {
  const drives = useDrives()
  const members = useMembers()
  const view = useItem(item.id)
  const download = useDownload(item)
  const drive = drives.data?.find((candidate) => candidate.id === item.drive_id)
  const driveName = drive?.kind === 'personal' ? 'My Drive' : (drive?.name ?? 'Shared drive')
  const owner = drive?.kind === 'personal' ? (members.data?.find((member) => member.user_id === drive.owner_user_id)?.display_name ?? '') : driveName
  const location = [driveName, ...(view.data?.path.map((crumb) => crumb.name) ?? [])].join(' / ')
  const rows: [string, string][] = [
    ['Type', item.kind === 'folder' ? 'Folder' : (item.media_type ?? 'File')],
    ['Size', item.kind === 'folder' ? '—' : formatBytes(item.byte_size)],
    ['Owner', owner],
    ['Location', location],
    ['Modified', fullDate(item.updated_at)],
    ['Created', fullDate(item.created_at)],
  ]
  return (
    <Sheet visible={visible} title={item.name} onClose={onClose}>
      <ScrollView className="shrink" contentContainerClassName="gap-3 px-4 pb-2">
        {rows.map(([label, value]) => (
          <View key={label}>
            <Text className="text-[12px] text-muted-foreground">{label}</Text>
            <Text className="text-[14px]">{value || '—'}</Text>
          </View>
        ))}
        {item.kind === 'file' ? <Button label="Download" icon="download" variant="outline" loading={download.busy} onPress={() => void download.run()} /> : null}
        {download.error ? <Text className="text-[12px] text-destructive">{download.error}</Text> : null}
      </ScrollView>
    </Sheet>
  )
}
