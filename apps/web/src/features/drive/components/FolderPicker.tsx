import { useState } from 'react'
import { Folder } from 'reicon-react'
import type { DriveCrumb } from '@orbit/api/generated/types.gen'
import { Modal } from '@/components/common/Modal'
import { Button } from '@/components/ui/button'
import { DialogClose } from '@/components/ui/dialog'
import { Select, SelectContent, SelectItem, SelectTrigger, SelectValue } from '@/components/ui/select'
import { Spinner } from '@/components/ui/spinner'
import { useWorkspace } from '@/features/workspaces/workspaceContext'
import { useChildren } from '../api/items'

interface FolderPickerProps {
  title: string
  confirmLabel: string
  driveId: string
  driveName: string
  /** Items that must not be picked, nor entered: the folders being moved. */
  exclude: ReadonlySet<string>
  /** `null`: the drive root. */
  onPick: (parentId: string | null) => void
  onClose: () => void
  /** When given, the dialog also lets the user switch between these drives; `onDriveChange` receives the new drive. */
  drives?: { id: string; name: string }[]
  onDriveChange?: (driveId: string) => void
}

/** A dialog that walks the folders of one drive and answers with the one the user chooses. */
export function FolderPicker({ title, confirmLabel, driveId, driveName, exclude, onPick, onClose, drives, onDriveChange }: FolderPickerProps) {
  const { workspace } = useWorkspace()
  const [trail, setTrail] = useState<DriveCrumb[]>([])
  const current = trail.at(-1)?.id ?? null
  const children = useChildren(workspace.id, driveId, current)
  const folders = (children.data?.pages.flatMap((page) => page.items) ?? []).filter((item) => item.kind === 'folder' && item.status === 'ready' && !exclude.has(item.id))
  return (
    <Modal title={title} onClose={onClose} className="sm:max-w-md">
      {drives && drives.length > 1 && onDriveChange ? (
        <Select
          items={drives.map((drive) => ({ value: drive.id, label: drive.name }))}
          value={driveId}
          onValueChange={(next) => {
            if (!next || next === driveId) return
            setTrail([])
            onDriveChange(next)
          }}
        >
          <SelectTrigger size="sm" aria-label="Drive" className="w-full">
            <SelectValue />
          </SelectTrigger>
          <SelectContent>
            {drives.map((drive) => (
              <SelectItem key={drive.id} value={drive.id}>
                {drive.name}
              </SelectItem>
            ))}
          </SelectContent>
        </Select>
      ) : null}
      <nav aria-label="Location" className="flex flex-wrap items-center gap-1 text-[0.8125rem] text-muted-foreground">
        {[{ id: null as string | null, name: driveName }, ...trail].map((crumb, index, all) => (
          <span key={crumb.id ?? 'root'} className="inline-flex items-center gap-1">
            {index > 0 ? <span aria-hidden="true">/</span> : null}
            {index === all.length - 1 ? (
              <span className="font-medium text-foreground">{crumb.name}</span>
            ) : (
              <button type="button" className="hover:text-foreground" onClick={() => setTrail(trail.slice(0, index))}>
                {crumb.name}
              </button>
            )}
          </span>
        ))}
      </nav>
      <div className="max-h-72 min-h-40 overflow-y-auto rounded-md border p-1">
        {children.isPending ? <Spinner className="m-auto mt-12 text-muted-foreground" /> : null}
        {children.isError ? <p className="p-3 text-sm text-destructive">Could not load the folders.</p> : null}
        {children.isSuccess && folders.length === 0 ? <p className="p-3 text-sm text-muted-foreground">No folders here.</p> : null}
        {folders.map((folder) => (
          <button key={folder.id} type="button" className="flex h-8 w-full items-center gap-2 rounded-md px-2 text-left text-[0.8125rem] outline-none hover:bg-muted focus-visible:ring-2 focus-visible:ring-ring/50" onClick={() => setTrail([...trail, { id: folder.id, name: folder.name }])}>
            <Folder className="size-4 shrink-0 text-primary" />
            <span className="min-w-0 truncate">{folder.name}</span>
          </button>
        ))}
        {children.hasNextPage ? (
          <Button type="button" variant="ghost" size="sm" disabled={children.isFetchingNextPage} onClick={() => void children.fetchNextPage()}>
            Load more
          </Button>
        ) : null}
      </div>
      <div className="flex justify-end gap-2">
        <DialogClose render={<Button type="button" variant="outline" />}>Cancel</DialogClose>
        <Button type="button" onClick={() => onPick(current)}>
          {confirmLabel}
        </Button>
      </div>
    </Modal>
  )
}
