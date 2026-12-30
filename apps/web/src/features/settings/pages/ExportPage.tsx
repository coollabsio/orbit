import { useState } from 'react'
import { Download } from 'reicon-react'
import { toast } from 'sonner'
import type { WorkspaceExport } from '@orbit/api/generated/types.gen'
import { ApiProblem } from '@orbit/api/problem'
import { SettingsCard } from '@/components/common/SettingsCard'
import { Button, buttonVariants } from '@/components/ui/button'
import { Spinner } from '@/components/ui/spinner'
import { isActiveExport, useStartWorkspaceExport, useWorkspaceExports } from '@/features/settings/api/exports'
import { SettingsRow } from '@/features/settings/components/SettingsParts'
import { useCan } from '@/features/workspaces/permissions'
import { useWorkspace } from '@/features/workspaces/workspaceContext'
import { formatSize } from '@/lib/attachmentLib'

const TITLE = 'Export workspace'

/** A ZIP of the whole workspace (tasks, pages, chat and files) to download and keep. */
export function ExportPage() {
  const { workspace } = useWorkspace()
  const full = useCan('workspace.export')
  const personal = useCan('workspace.export_personal')
  const canExport = full || personal
  const [privateOnly, setPrivateOnly] = useState(false)
  const mode = personal && (!full || privateOnly) ? 'personal' : 'full'
  const title = mode === 'personal' ? 'Personal export' : TITLE
  const description = mode === 'personal'
    ? 'Download your private pages, private channels and direct messages. Import the ZIP on the new server in Settings → Data management → Import → Orbit. The download expires after 7 days.'
    : 'Download projects, tasks, pages, chats and files you can access. Other members can move their private data with a personal export. Import the ZIP in Settings → Data management → Import → Orbit within 7 days.'
  const exports = useWorkspaceExports(workspace.id, canExport, mode)
  const start = useStartWorkspaceExport(workspace.id, mode)
  if (!canExport) return <SettingsCard title={title}><p className="m-0 text-muted-foreground">You do not have permission to export data.</p></SettingsCard>
  const active = exports.data?.some(isActiveExport) ?? false
  return (
    <SettingsCard
      title={title}
      description={description}
      actions={
        <>
          {full && personal ? (
            <Button variant="outline" onClick={() => setPrivateOnly(!privateOnly)}>
              {privateOnly ? 'Switch to workspace export' : 'Switch to personal export'}
            </Button>
          ) : null}
          <Button
            disabled={active || start.isPending || !exports.isSuccess}
            onClick={() => start.mutate(undefined, {
              onSuccess: () => toast('Export started'),
              onError: (error) => toast.error(error instanceof ApiProblem ? error.detail : 'The export could not be started.'),
            })}
          >
            {active ? 'Export in progress' : mode === 'personal' ? 'Start personal export' : 'Start export'}
          </Button>
        </>
      }
      flush
    >
      <div className="flex flex-col divide-y text-[0.8125rem]">
        {exports.isError ? <SettingsRow role="alert">Exports could not be loaded. <Button variant="ghost" onClick={() => void exports.refetch()}>Retry</Button></SettingsRow> : null}
        {exports.data?.length === 0 ? <SettingsRow className="text-muted-foreground">No exports yet.</SettingsRow> : null}
        {exports.data?.map((item) => <ExportRow key={item.id} workspaceId={workspace.id} item={item} />)}
      </div>
    </SettingsCard>
  )
}

function ExportRow({ workspaceId, item }: { workspaceId: string; item: WorkspaceExport }) {
  const created = new Date(item.created_at).toLocaleString()
  const expires = new Date(item.expires_at).toLocaleString()
  return (
    <SettingsRow className="flex-nowrap">
      <div className="flex min-w-0 flex-1 flex-col gap-0.5">
        <span className="font-medium text-foreground">
          <time dateTime={item.created_at}>{created}</time>
        </span>
        {item.status === 'ready' ? (
          <span className="text-xs text-muted-foreground/70">{formatSize(item.size_bytes ?? 0)} · Deleted on {expires}</span>
        ) : item.status === 'failed' ? (
          <span className="text-xs text-destructive">The export failed. Start a new one.</span>
        ) : (
          <span role="status" className="flex items-center gap-1.5 text-xs text-muted-foreground">
            <Spinner role="presentation" aria-hidden aria-label={undefined} className="size-3.5" />
            {item.status === 'queued' ? 'Waiting to start…' : 'Preparing the archive…'}
          </span>
        )}
      </div>
      {item.status === 'ready' ? (
        <a
          href={`/api/v1/workspaces/${encodeURIComponent(workspaceId)}/exports/${encodeURIComponent(item.id)}/download${item.mode === 'personal' ? '?mode=personal' : ''}`}
          download
          className={buttonVariants({ variant: 'outline', size: 'sm' })}
          aria-label={`Download export from ${created}`}
        >
          <Download className="size-4" />
          Download
        </a>
      ) : null}
    </SettingsRow>
  )
}
