import { cn } from 'cn'
import { Xmark as Close } from 'reicon-react'
import type { DriveItem } from '@orbit/api/generated/types.gen'
import { Button } from '@/components/ui/button'
import { Spinner } from '@/components/ui/spinner'
import { useWorkspace } from '@/features/workspaces/workspaceContext'
import { useItem } from '../api/items'
import { formatBytes } from '../driveLib'
import { ItemIcon } from './DriveList'

const when = (iso: string) => new Date(iso).toLocaleString(undefined, { dateStyle: 'medium', timeStyle: 'short' })

/** The side panel of one item: what the item and its path say. Who can open it is the share dialog's job. */
export function DetailsPanel({ item, ownerName, driveName, onClose, className }: { item: DriveItem; ownerName: string; driveName: string; onClose: () => void; className?: string }) {
  const { workspace } = useWorkspace()
  const view = useItem(workspace.id, item.id)
  const location = [driveName, ...(view.data?.path.map((crumb) => crumb.name) ?? [])].join(' / ')
  const rows: [string, string][] = [
    ['Type', item.kind === 'folder' ? 'Folder' : (item.media_type ?? 'File')],
    ['Size', item.kind === 'folder' ? '—' : formatBytes(item.byte_size)],
    ['Owner', ownerName],
    ['Location', view.isPending ? '…' : location],
    ['Modified', when(item.updated_at)],
    ['Created', when(item.created_at)],
  ]
  return (
    <aside aria-label="Details" className={cn('flex w-72 shrink-0 flex-col border-l max-[899px]:absolute max-[899px]:inset-y-0 max-[899px]:right-0 max-[899px]:z-10 max-[899px]:bg-background', className)}>
      <div className="flex min-h-12 items-center gap-2 border-b px-3">
        <ItemIcon item={item} />
        <span className="min-w-0 flex-1 truncate text-[0.8125rem] font-semibold">{item.name}</span>
        <Button type="button" variant="ghost" size="icon-xs" aria-label="Close details" onClick={onClose}>
          <Close />
        </Button>
      </div>
      <dl className="flex flex-col gap-3 p-3 text-[0.8125rem]">
        {rows.map(([label, value]) => (
          <div key={label}>
            <dt className="text-xs text-muted-foreground">{label}</dt>
            <dd className="break-words">{label === 'Location' && view.isPending ? <Spinner className="size-3.5" /> : value}</dd>
          </div>
        ))}
      </dl>
    </aside>
  )
}
