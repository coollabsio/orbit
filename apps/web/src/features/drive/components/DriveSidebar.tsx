import { useState, type ComponentType } from 'react'
import { NavLink } from 'react-router'
import { Add as Plus, Clock, Folder, People, Setting2 as Settings, Star, Trash } from 'reicon-react'
import { cn } from 'cn'
import { Button } from '@/components/ui/button'
import { Emoji } from '@/components/common/Emoji'
import { Tip } from '@/components/common/Tip'
import { InAppSidebar, SidebarListHeader } from '@/app/shell/InAppSidebar'
import { useInAppSidebar } from '@/app/shell/sidebarSlot'
import { useWorkspace } from '@/features/workspaces/workspaceContext'
import { useDrives } from '../api/drives'
import { NewDriveModal } from './NewDriveModal'

const rowClass =
  'flex h-8 w-full min-w-0 items-center gap-2 rounded-md px-2 text-[0.8125rem] font-medium text-sidebar-nav transition-colors outline-none hover:bg-sidebar-accent/50 hover:text-sidebar-nav-active focus-visible:ring-2 focus-visible:ring-ring/50 aria-[current=page]:bg-sidebar-accent/70 aria-[current=page]:text-sidebar-nav-active'

function Row({ to, end = true, icon: Icon, emoji, label }: { to: string; end?: boolean; icon: ComponentType<{ className?: string }>; /** Replaces the icon. */ emoji?: string | null; label: string }) {
  return (
    <NavLink to={to} end={end} className={rowClass}>
      {emoji ? (
        <span aria-hidden="true" className="max-w-12 min-w-4 shrink-0 truncate text-center leading-none">
          <Emoji value={emoji} />
        </span>
      ) : (
        <Icon className="size-4 shrink-0" />
      )}
      <span className="min-w-0 flex-1 truncate">{label}</span>
    </NavLink>
  )
}

/**
 * Drive's list in the app sidebar: My Drive, the views, the trash and the shared drives. Renders nothing where the
 * sidebar has no room for a page list (the phone drawer holds it instead).
 */
export function DriveSidebar({ onSettings }: { onSettings?: (driveId: string) => void }) {
  const inAppSidebar = useInAppSidebar()
  const { workspace } = useWorkspace()
  const drives = useDrives(workspace.id)
  const [creating, setCreating] = useState(false)
  const shared = (drives.data ?? []).filter((drive) => drive.kind === 'shared')
  if (!inAppSidebar) return null

  return (
    <InAppSidebar>
      <section className="flex min-h-0 min-w-0 flex-1 flex-col">
        <nav aria-label="Drive" className="flex min-h-0 flex-1 flex-col gap-0.5 overflow-y-auto px-2 pb-2">
          <Row to="/drive" icon={Folder} label="My Drive" />
          <Row to="/drive/shared" icon={People} label="Shared with me" />
          <Row to="/drive/recent" icon={Clock} label="Recent" />
          <Row to="/drive/starred" icon={Star} label="Starred" />
          <Row to="/drive/trash" end={false} icon={Trash} label="Trash" />
        </nav>
        <SidebarListHeader label="Shared drives">
          <Tip label="New shared drive" side="bottom">
            <Button type="button" variant="ghost" size="icon-xs" aria-label="New shared drive" onClick={() => setCreating(true)}>
              <Plus />
            </Button>
          </Tip>
        </SidebarListHeader>
        <div data-slot="shared-drives" className={cn('flex max-h-[50%] flex-col gap-0.5 overflow-y-auto px-2 pb-2')}>
          {shared.map((drive) => (
            <div key={drive.id} className="group/drive relative">
              <Row to={`/drive/${drive.id}`} end={false} icon={Folder} emoji={drive.icon} label={drive.name ?? 'Shared drive'} />
              {onSettings && drive.role === 'manager' ? (
                <Button
                  type="button"
                  variant="ghost"
                  size="icon-xs"
                  aria-label={`Settings of ${drive.name ?? 'shared drive'}`}
                  className="absolute top-1/2 right-1 -translate-y-1/2 opacity-0 transition-opacity group-hover/drive:opacity-100 focus-visible:opacity-100 max-md:opacity-100"
                  onClick={() => onSettings(drive.id)}
                >
                  <Settings />
                </Button>
              ) : null}
            </div>
          ))}
        </div>
      </section>
      {creating ? <NewDriveModal onClose={() => setCreating(false)} /> : null}
    </InAppSidebar>
  )
}
