import { ScrollView, View } from 'react-native'

import { useDriveUploads } from '../../hooks/drive'
import { formatBytes } from '../../drive/driveLib'
import type { UploadEntry } from '../../drive/uploadQueue'
import { Icon, IconButton, Spinner, Text } from '../../ui'
import { useTheme } from '../../theme'

const ACTIVE = new Set<UploadEntry['state']>(['queued', 'uploading', 'processing'])

/** `0..1` of the bytes sent across the uploads that are not finished. */
export function uploadFraction(entries: readonly UploadEntry[]): number {
  const active = entries.filter((entry) => ACTIVE.has(entry.state))
  const total = active.reduce((sum, entry) => sum + entry.size, 0)
  if (total <= 0) return 0
  return Math.min(1, active.reduce((sum, entry) => sum + Math.min(entry.sent, entry.size), 0) / total)
}

/**
 * The progress of the upload queue, above the dock: one line with a bar, and a row for each file (cancel while it
 * runs, retry or dismiss when it failed). It hides when the queue is empty. The queue outlives the screens.
 */
export function UploadBar() {
  const { colors } = useTheme()
  const { uploads, cancel, retry, clearFinished } = useDriveUploads()
  if (uploads.length === 0) return null
  const active = uploads.filter((entry) => ACTIVE.has(entry.state))
  const failed = uploads.filter((entry) => entry.state === 'failed')
  const percent = Math.round(uploadFraction(uploads) * 100)
  const summary = active.length > 0 ? `Uploading ${active.length} ${active.length === 1 ? 'file' : 'files'} · ${percent}%` : failed.length > 0 ? `${failed.length} ${failed.length === 1 ? 'upload' : 'uploads'} failed` : 'Uploads complete'
  return (
    <View accessibilityLabel="Uploads" className="border-t border-border bg-card">
      <View className="min-h-10 flex-row items-center gap-2 px-4">
        {active.length > 0 ? <Spinner /> : <Icon name={failed.length > 0 ? 'warning' : 'checkCircle'} size={16} color={failed.length > 0 ? colors.destructive : colors.primary} />}
        <Text numberOfLines={1} className="flex-1 font-noto-medium text-[13px]">
          {summary}
        </Text>
        {active.length === 0 ? <IconButton icon="close" label="Dismiss the uploads" onPress={clearFinished} /> : null}
      </View>
      {active.length > 0 ? (
        <View accessibilityRole="progressbar" accessibilityValue={{ min: 0, max: 100, now: percent }} className="mx-4 mb-1 h-1 overflow-hidden rounded-full bg-muted">
          {/* the width is the measured progress */}
          <View className="h-1 rounded-full bg-primary" style={{ width: `${percent}%` }} />
        </View>
      ) : null}
      <ScrollView className="max-h-36" contentContainerClassName="pb-1">
        {uploads.map((entry) => (
          <View key={entry.id} className="min-h-9 flex-row items-center gap-2 pl-4 pr-2">
            <View className="min-w-0 flex-1">
              <Text numberOfLines={1} className="text-[13px]">
                {entry.name}
              </Text>
              {entry.state === 'failed' ? (
                <Text numberOfLines={2} className="text-[12px] text-destructive">
                  {entry.error ?? 'The upload failed.'}
                </Text>
              ) : (
                <Text className="text-[12px] text-muted-foreground">{entry.state === 'queued' ? 'Waiting' : entry.state === 'processing' ? 'Processing…' : entry.state === 'done' ? 'Done' : `${formatBytes(entry.sent)} of ${formatBytes(entry.size)}`}</Text>
              )}
            </View>
            {entry.state === 'failed' ? <IconButton icon="refresh" label={`Retry ${entry.name}`} onPress={() => retry(entry.id)} /> : null}
            {entry.state !== 'done' && entry.state !== 'processing' ? <IconButton icon="close" label={`Cancel ${entry.name}`} onPress={() => cancel(entry.id)} /> : null}
          </View>
        ))}
      </ScrollView>
    </View>
  )
}
