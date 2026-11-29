import { useEffect, useRef, useState, type DragEvent, type MouseEvent } from 'react'
import { ArrowDown, ArrowUp, Folder } from 'reicon-react'
import { cn } from 'cn'
import type { DriveCrumb, DriveItem } from '@orbit/api/generated/types.gen'
import { Badge } from '@/components/ui/badge'
import { Button } from '@/components/ui/button'
import { Input } from '@/components/ui/input'
import { Spinner } from '@/components/ui/spinner'
import { Table, TableBody, TableCell, TableHead, TableHeader, TableRow } from '@/components/ui/table'
import type { DriveSort, DriveSortKey } from '../api/items'
import { fileIcon, formatBytes, formatModified, viewerKind } from '../driveLib'
import { ItemContextMenu, ItemMenuButton, type ItemHandlers, type ItemMenuContext } from './ItemMenu'
import { usePressProps } from './usePressProps'

export interface BrowserRow {
  item: DriveItem
  /** The ancestors the caller may see; only the search shows them. */
  path: DriveCrumb[]
}

export type SelectEvent = Pick<MouseEvent, 'shiftKey' | 'metaKey' | 'ctrlKey'>

/** A place a drag can end: a folder (`parentId`) or a drive root (`null`). */
export interface DropTarget {
  driveId: string
  parentId: string | null
}

/** What the list and the grid share: the rows, the selection and every gesture. The browser owns the state. */
export interface BrowserViewProps {
  rows: BrowserRow[]
  selected: ReadonlySet<string>
  /** `null`: the rows keep the server's order (Recent). */
  sort: DriveSort | null
  onSort: (key: DriveSortKey) => void
  ownerOf: (item: DriveItem) => string
  menuCtx: (item: DriveItem) => ItemMenuContext
  handlers: ItemHandlers
  onSelect: (item: DriveItem, event: SelectEvent) => void
  onContextSelect: (item: DriveItem) => void
  onOpen: (item: DriveItem) => void
  renamingId: string | null
  onRenameSubmit: (item: DriveItem, name: string) => void
  onRenameCancel: () => void
  dragProps: (item: DriveItem) => { draggable: boolean; onDragStart: (event: DragEvent) => void; onDragEnd: () => void }
  dropProps: (target: DropTarget | null) => { onDragOver: (event: DragEvent) => void; onDragLeave: (event: DragEvent) => void; onDrop: (event: DragEvent) => void }
  /** The key of the folder a drag is over (`parentId`). */
  overKey: string | null
}

export function ItemIcon({ item, className }: { item: DriveItem; className?: string }) {
  if (item.status === 'processing') return <Spinner aria-label="Processing" className={cn('size-4 text-muted-foreground', className)} />
  const Icon = item.kind === 'folder' ? Folder : fileIcon(viewerKind(item.media_type, item.name))
  return <Icon className={cn('size-4 shrink-0 text-muted-foreground', item.kind === 'folder' && 'text-primary', className)} />
}

export function FailedBadge({ onRemove }: { onRemove: () => void }) {
  return (
    <span className="inline-flex items-center gap-1">
      <Badge variant="destructive">Upload failed</Badge>
      <Button type="button" variant="ghost" size="xs" onClick={(event) => { event.stopPropagation(); onRemove() }} onDoubleClick={(event) => event.stopPropagation()}>
        Remove
      </Button>
    </span>
  )
}

/** The name as an input: Enter or blur saves, Escape cancels. */
export function RenameInput({ item, onSubmit, onCancel }: { item: DriveItem; onSubmit: (name: string) => void; onCancel: () => void }) {
  const [value, setValue] = useState(item.name)
  const done = useRef(false)
  const ref = useRef<HTMLInputElement>(null)
  useEffect(() => {
    const input = ref.current
    if (!input) return
    input.focus()
    const dot = item.kind === 'folder' ? -1 : item.name.lastIndexOf('.')
    input.setSelectionRange(0, dot > 0 ? dot : item.name.length)
  }, [item.kind, item.name])
  const finish = (save: boolean) => {
    if (done.current) return
    done.current = true
    const name = value.trim()
    if (save && name && name !== item.name) onSubmit(name)
    else onCancel()
  }
  return (
    <Input
      ref={ref}
      aria-label="Name"
      value={value}
      maxLength={255}
      className="h-7"
      onChange={(event) => setValue(event.target.value)}
      onClick={(event) => event.stopPropagation()}
      onDoubleClick={(event) => event.stopPropagation()}
      onKeyDown={(event) => {
        event.stopPropagation()
        if (event.key === 'Enter') finish(true)
        else if (event.key === 'Escape') finish(false)
      }}
      onBlur={() => finish(true)}
    />
  )
}

function SortHead({ label, sortKey, sort, onSort, className }: { label: string; sortKey?: DriveSortKey; sort: DriveSort | null; onSort: (key: DriveSortKey) => void; className?: string }) {
  const active = sortKey !== undefined && sort?.sort === sortKey
  return (
    <TableHead className={className} aria-sort={active ? (sort.desc ? 'descending' : 'ascending') : undefined}>
      {sortKey ? (
        <button type="button" className="inline-flex items-center gap-1 outline-none hover:text-foreground focus-visible:text-foreground" onClick={() => onSort(sortKey)}>
          {label}
          {active ? sort?.desc ? <ArrowDown className="size-3" /> : <ArrowUp className="size-3" /> : null}
        </button>
      ) : (
        label
      )}
    </TableHead>
  )
}

/** The rows as a table. A click selects, a double click (on touch, a tap) opens, a drag moves. */
export function DriveList(props: BrowserViewProps) {
  const { rows, selected, sort, onSort, ownerOf, menuCtx, handlers, onSelect, onContextSelect, onOpen, renamingId, onRenameSubmit, onRenameCancel, dragProps, dropProps, overKey } = props
  const pressProps = usePressProps({ onSelect, onOpen })
  return (
    <Table>
      <TableHeader>
        <TableRow className="hover:bg-transparent">
          <SortHead label="Name" sortKey="name" sort={sort} onSort={onSort} />
          <SortHead label="Owner" sort={sort} onSort={onSort} className="hidden w-48 md:table-cell" />
          <SortHead label="Modified" sortKey="modified" sort={sort} onSort={onSort} className="hidden w-36 sm:table-cell" />
          <SortHead label="Size" sortKey="size" sort={sort} onSort={onSort} className="hidden w-24 text-right sm:table-cell" />
          <TableHead className="w-10"><span className="sr-only">Actions</span></TableHead>
        </TableRow>
      </TableHeader>
      <TableBody>
        {rows.map(({ item, path }) => {
          const isSelected = selected.has(item.id)
          const folder = item.kind === 'folder' && item.status === 'ready'
          const drop = folder ? dropProps({ driveId: item.drive_id, parentId: item.id }) : {}
          return (
            <ItemContextMenu
              key={item.id}
              item={item}
              ctx={menuCtx(item)}
              handlers={handlers}
              trigger={
                <TableRow
                  data-item-id={item.id}
                  aria-selected={isSelected}
                  tabIndex={isSelected ? 0 : -1}
                  data-state={isSelected ? 'selected' : undefined}
                  className={cn('group cursor-default select-none', overKey === item.id && 'bg-primary/10 outline outline-1 -outline-offset-1 outline-primary')}
                  {...pressProps(item)}
                  onContextMenu={() => onContextSelect(item)}
                  {...dragProps(item)}
                  {...drop}
                />
              }
            >
              <TableCell className="max-w-0">
                <div className="flex min-w-0 items-center gap-2">
                  <ItemIcon item={item} />
                  {renamingId === item.id ? (
                    <RenameInput item={item} onSubmit={(name) => onRenameSubmit(item, name)} onCancel={onRenameCancel} />
                  ) : (
                    <span className="min-w-0 flex-1">
                      <span className="block truncate">{item.name}</span>
                      {path.length > 0 ? <span className="block truncate text-xs text-muted-foreground">{path.map((crumb) => crumb.name).join(' / ')}</span> : null}
                    </span>
                  )}
                  {item.status === 'failed' ? <FailedBadge onRemove={() => handlers.onRemove(item)} /> : null}
                </div>
              </TableCell>
              <TableCell className="hidden truncate text-muted-foreground md:table-cell">{ownerOf(item)}</TableCell>
              <TableCell className="hidden whitespace-nowrap text-muted-foreground sm:table-cell">{formatModified(item.updated_at)}</TableCell>
              <TableCell className="hidden whitespace-nowrap text-right text-muted-foreground tabular-nums sm:table-cell">{item.kind === 'folder' ? '—' : formatBytes(item.byte_size)}</TableCell>
              <TableCell className="w-10 p-1">
                <span className="hover-fine:opacity-0 hover-fine:group-hover:opacity-100 hover-fine:group-focus-within:opacity-100 flex justify-end transition-opacity">
                  <ItemMenuButton item={item} ctx={menuCtx(item)} handlers={handlers} />
                </span>
              </TableCell>
            </ItemContextMenu>
          )
        })}
      </TableBody>
    </Table>
  )
}
