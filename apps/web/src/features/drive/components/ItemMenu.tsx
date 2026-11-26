import type { ComponentType, ReactElement, ReactNode } from 'react'
import { Copy, Download, Edit, Folder, InfoCircle, MoreH, Refresh, Share, Star, Trash, ArrowRight } from 'reicon-react'
import type { DriveItem } from '@orbit/api/generated/types.gen'
import { Button } from '@/components/ui/button'
import { ContextMenu, ContextMenuContent, ContextMenuItem, ContextMenuSeparator, ContextMenuTrigger } from '@/components/ui/context-menu'
import { DropdownMenu, DropdownMenuContent, DropdownMenuItem, DropdownMenuSeparator, DropdownMenuTrigger } from '@/components/ui/dropdown-menu'
import { canEditRole, downloadUrl } from '../driveLib'

/** What a menu entry does with the item (or the selection that holds it). The browser fills these in. */
export interface ItemHandlers {
  onOpen: (item: DriveItem) => void
  onRename: (item: DriveItem) => void
  onMove: (item: DriveItem) => void
  onCopy: (item: DriveItem) => void
  onStar: (item: DriveItem, starred: boolean) => void
  /** The share dialog is a later task; until it lands the entry stays visible and does nothing. */
  onShare: (item: DriveItem) => void
  onDetails: (item: DriveItem) => void
  onTrash: (item: DriveItem) => void
  /** A failed upload: delete it for good, no confirm. */
  onRemove: (item: DriveItem) => void
  onRestore: (item: DriveItem) => void
  onDeleteForever: (item: DriveItem) => void
}

export interface ItemMenuContext {
  workspaceId: string
  inTrash: boolean
  starred: boolean
  /** False when the selection spans several drives: move and copy need one. */
  sameDrive: boolean
}

type Entry = { key: string; label: string; icon: ComponentType<{ className?: string }>; run?: () => void; href?: string; destructive?: boolean; separatorBefore?: boolean; disabled?: boolean }

/** The entries of an item's menu; both the `…` button and the right-click menu show this list. */
function entriesFor(item: DriveItem, ctx: ItemMenuContext, handlers: ItemHandlers): Entry[] {
  if (ctx.inTrash) {
    return [
      { key: 'restore', label: 'Restore', icon: Refresh, run: () => handlers.onRestore(item) },
      { key: 'delete', label: 'Delete forever', icon: Trash, run: () => handlers.onDeleteForever(item), destructive: true },
    ]
  }
  if (item.status !== 'ready') {
    return item.status === 'failed'
      ? [{ key: 'remove', label: 'Remove', icon: Trash, run: () => handlers.onRemove(item), destructive: true }]
      : [{ key: 'details', label: 'Details', icon: InfoCircle, run: () => handlers.onDetails(item) }]
  }
  const edit = canEditRole(item.role)
  const entries: Entry[] = [
    { key: 'open', label: 'Open', icon: Folder, run: () => handlers.onOpen(item) },
    { key: 'download', label: 'Download', icon: Download, href: downloadUrl(ctx.workspaceId, item) },
  ]
  if (edit) entries.push({ key: 'rename', label: 'Rename', icon: Edit, run: () => handlers.onRename(item), separatorBefore: true }, { key: 'move', label: 'Move', icon: ArrowRight, run: () => handlers.onMove(item), disabled: !ctx.sameDrive })
  entries.push(
    { key: 'copy', label: 'Copy', icon: Copy, run: () => handlers.onCopy(item), separatorBefore: !edit, disabled: !ctx.sameDrive },
    { key: 'star', label: ctx.starred ? 'Unstar' : 'Star', icon: Star, run: () => handlers.onStar(item, !ctx.starred) },
    { key: 'share', label: 'Share', icon: Share, run: () => handlers.onShare(item), separatorBefore: true },
    { key: 'details', label: 'Details', icon: InfoCircle, run: () => handlers.onDetails(item) },
  )
  if (edit) entries.push({ key: 'trash', label: 'Move to trash', icon: Trash, run: () => handlers.onTrash(item), destructive: true, separatorBefore: true })
  return entries
}

interface MenuProps {
  item: DriveItem
  ctx: ItemMenuContext
  handlers: ItemHandlers
}

/** The `…` button of a row or card. */
export function ItemMenuButton({ item, ctx, handlers }: MenuProps) {
  const entries = entriesFor(item, ctx, handlers)
  return (
    <DropdownMenu>
      <DropdownMenuTrigger render={<Button type="button" variant="ghost" size="icon-xs" aria-label={`Actions for ${item.name}`} onClick={(event) => event.stopPropagation()} onDoubleClick={(event) => event.stopPropagation()} />}>
        <MoreH />
      </DropdownMenuTrigger>
      <DropdownMenuContent align="end" className="w-auto min-w-40">
        {entries.map(({ key, label, icon: Icon, run, href, destructive, separatorBefore, disabled }) => (
          <span key={key} className="contents">
            {separatorBefore ? <DropdownMenuSeparator /> : null}
            <DropdownMenuItem variant={destructive ? 'destructive' : 'default'} disabled={disabled} onClick={run} {...(href ? { render: <a href={href} download /> } : {})}>
              <Icon className="size-4" />
              {label}
            </DropdownMenuItem>
          </span>
        ))}
      </DropdownMenuContent>
    </DropdownMenu>
  )
}

/** Makes `trigger` (a row or a card) open the item's menu on right click. */
export function ItemContextMenu({ item, ctx, handlers, trigger, onOpenChange, children }: MenuProps & { trigger: ReactElement; onOpenChange?: (open: boolean) => void; children: ReactNode }) {
  const entries = entriesFor(item, ctx, handlers)
  return (
    <ContextMenu onOpenChange={onOpenChange}>
      <ContextMenuTrigger render={trigger}>{children}</ContextMenuTrigger>
      <ContextMenuContent className="w-auto min-w-40">
        {entries.map(({ key, label, icon: Icon, run, href, destructive, separatorBefore, disabled }) => (
          <span key={key} className="contents">
            {separatorBefore ? <ContextMenuSeparator /> : null}
            <ContextMenuItem variant={destructive ? 'destructive' : 'default'} disabled={disabled} onClick={run} {...(href ? { render: <a href={href} download /> } : {})}>
              <Icon className="size-4" />
              {label}
            </ContextMenuItem>
          </span>
        ))}
      </ContextMenuContent>
    </ContextMenu>
  )
}
