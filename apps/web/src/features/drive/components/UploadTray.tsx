import { useEffect, useState } from 'react'
import { useQueryClient } from '@tanstack/react-query'
import { ArrowDown2 as Down, ArrowUp2 as Up, Refresh, Xmark as Close } from 'reicon-react'
import { queryKeys } from '@/api/queryKeys'
import { Button } from '@/components/ui/button'
import { Progress } from '@/components/ui/progress'
import { Spinner } from '@/components/ui/spinner'
import { cancel, clearFinished, deps, retry, useUploads, type UploadEntry } from '../uploadQueue'
import { formatBytes } from '../driveLib'

const percent = (entries: UploadEntry[]) => {
  const total = entries.reduce((sum, entry) => sum + entry.size, 0)
  if (total === 0) return 100
  const sent = entries.reduce((sum, entry) => sum + (entry.state === 'uploading' || entry.state === 'queued' ? entry.sent : entry.size), 0)
  return Math.min(100, Math.round((sent / total) * 100))
}

function Row({ entry }: { entry: UploadEntry }) {
  const label =
    entry.state === 'failed' ? (entry.error ?? 'The upload failed.') : entry.state === 'processing' ? 'Processing' : entry.state === 'queued' ? 'Waiting' : entry.state === 'done' ? formatBytes(entry.size) : `${formatBytes(entry.sent)} of ${formatBytes(entry.size)}`
  return (
    <li className="flex items-center gap-2 px-3 py-1.5 text-sm">
      <div className="min-w-0 flex-1">
        <div className="truncate">{entry.name}</div>
        <div className={entry.state === 'failed' ? 'truncate text-xs text-destructive' : 'truncate text-xs text-muted-foreground'}>{label}</div>
      </div>
      {entry.state === 'processing' ? <Spinner aria-label="Processing" className="size-4 text-muted-foreground" /> : null}
      {entry.state === 'failed' && entry.canRetry !== false ? (
        <Button type="button" variant="ghost" size="icon-xs" aria-label={`Retry ${entry.name}`} onClick={() => retry(entry.id)}>
          <Refresh />
        </Button>
      ) : null}
      {entry.state !== 'done' ? (
        <Button type="button" variant="ghost" size="icon-xs" aria-label={`Cancel ${entry.name}`} onClick={() => cancel(entry.id)}>
          <Close />
        </Button>
      ) : null}
    </li>
  )
}

/**
 * The uploads of this session: a card at the bottom right (above the dock on a phone) with the overall progress
 * and a row for each file.
 * It shows nothing until a file is queued, and its rows stay until the user clears them.
 */
export function UploadTray({ workspaceId }: { workspaceId: string }) {
  const entries = useUploads()
  const client = useQueryClient()
  const [open, setOpen] = useState(true)

  useEffect(() => {
    const refresh = (id: string) => void client.invalidateQueries({ queryKey: queryKeys.drive.all(id) })
    deps.onChanged = refresh
    return () => {
      if (deps.onChanged === refresh) deps.onChanged = () => {}
    }
  }, [client])

  if (entries.length === 0) return null
  const finished = entries.filter((entry) => entry.state === 'done').length
  const failed = entries.filter((entry) => entry.state === 'failed').length
  const busy = entries.length - finished - failed
  const summary = busy === 0 ? (failed > 0 ? `${failed} failed` : `${finished} uploaded`) : `${finished} of ${entries.length} · ${percent(entries)}%`
  return (
    <section aria-label="Uploads" data-workspace={workspaceId} className="fixed bottom-4 right-4 z-50 w-80 max-[899px]:bottom-[calc(5rem+env(safe-area-inset-bottom,0px))] max-sm:inset-x-2 max-sm:w-auto overflow-hidden rounded-lg border bg-popover text-popover-foreground shadow-lg">
      <header className="flex items-center gap-1 border-b px-3 py-2">
        <h2 className="flex-1 text-sm font-medium">{summary}</h2>
        <Button type="button" variant="ghost" size="icon-xs" aria-label={open ? 'Collapse uploads' : 'Expand uploads'} aria-expanded={open} onClick={() => setOpen(!open)}>
          {open ? <Down /> : <Up />}
        </Button>
        {busy === 0 ? (
          <Button type="button" variant="ghost" size="icon-xs" aria-label="Clear uploads" onClick={clearFinished}>
            <Close />
          </Button>
        ) : null}
      </header>
      {busy > 0 ? <Progress value={percent(entries)} className="gap-0" aria-label="Upload progress" /> : null}
      {open && busy + failed > 0 ? (
        <ul className="max-h-64 overflow-y-auto py-1">
          {entries.map((entry) => (
            <Row key={entry.id} entry={entry} />
          ))}
        </ul>
      ) : null}
    </section>
  )
}
