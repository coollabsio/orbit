import type { MouseEvent } from 'react'
import { cn } from 'cn'
import { formatBytes } from '../driveLib'
import { FailedBadge, ItemIcon, RenameInput, type BrowserViewProps } from './DriveList'
import { ItemContextMenu, ItemMenuButton } from './ItemMenu'

/** The rows as cards: the same selection, menu and drag gestures as the table. */
export function DriveGrid({ rows, selected, ownerOf, menuCtx, handlers, onSelect, onContextSelect, onOpen, renamingId, onRenameSubmit, onRenameCancel, dragProps, dropProps, overKey }: BrowserViewProps) {
  return (
    <div role="listbox" aria-multiselectable="true" aria-label="Files" className="grid grid-cols-[repeat(auto-fill,minmax(10rem,1fr))] gap-3 p-3">
      {rows.map(({ item }) => {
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
              <div
                data-item-id={item.id}
                role="option"
                aria-selected={isSelected}
                tabIndex={isSelected ? 0 : -1}
                className={cn(
                  'group relative flex cursor-default select-none flex-col gap-2 rounded-lg border bg-card p-3 transition-colors hover:bg-muted/50',
                  isSelected && 'border-primary bg-primary/5',
                  overKey === item.id && 'border-primary bg-primary/10',
                )}
                onClick={(event: MouseEvent) => onSelect(item, event)}
                onDoubleClick={() => onOpen(item)}
                onContextMenu={() => onContextSelect(item)}
                {...dragProps(item)}
                {...drop}
              />
            }
          >
            <div className="flex h-16 items-center justify-center rounded-md bg-muted/50">
              <ItemIcon item={item} className="size-8" />
            </div>
            <div className="min-w-0">
              {renamingId === item.id ? (
                <RenameInput item={item} onSubmit={(name) => onRenameSubmit(item, name)} onCancel={onRenameCancel} />
              ) : (
                <span className="block truncate text-[0.8125rem] font-medium">{item.name}</span>
              )}
              <span className="block truncate text-xs text-muted-foreground">{item.kind === 'folder' ? ownerOf(item) : `${formatBytes(item.byte_size)} · ${ownerOf(item)}`}</span>
              {item.status === 'failed' ? <FailedBadge onRemove={() => handlers.onRemove(item)} /> : null}
            </div>
            <span className="absolute right-1.5 top-1.5 hover-fine:opacity-0 hover-fine:group-hover:opacity-100 hover-fine:group-focus-within:opacity-100 transition-opacity">
              <ItemMenuButton item={item} ctx={menuCtx(item)} handlers={handlers} />
            </span>
          </ItemContextMenu>
        )
      })}
    </div>
  )
}
