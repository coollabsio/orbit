import { Link } from 'react-router'
import { toast } from 'sonner'
import type { AdminAlert, AlertKind } from '@orbit/api/generated/types.gen'
import { SettingsCard } from '@/components/common/SettingsCard'
import { Button, buttonVariants } from '@/components/ui/button'
import { useAdminAlerts, useDismissAdminAlert } from '@/features/admin/api'
import { SettingsRow } from '@/features/settings/components/SettingsParts'
import { mailProblem } from '@/features/settings/pages/mail/mailSettingsLib'
import { fullDate, timeOfDay } from '@/lib/format'

const TITLES: Record<AlertKind, string> = {
  certificate_renewal_failed: 'Mail certificate renewal failed',
  certificate_expiring: 'Mail certificate expires soon',
  dns_record_left: 'DNS record left at Cloudflare',
  backup_failed: 'Backup failed',
}

/** Instance problems that need an installation admin. */
export function AdminAlertsPage() {
  const alerts = useAdminAlerts(true)
  const dismiss = useDismissAdminAlert()
  return (
    <SettingsCard
      title="Alerts"
      description="Orbit opens an alert when something on this server needs an admin. An alert ends by itself when the problem ends. When System email is set, admins also get an email for a failed certificate renewal or backup."
      flush
    >
      <div className="flex flex-col divide-y text-[0.8125rem]">
        {alerts.isError ? <SettingsRow role="alert">Alerts could not be loaded. <Button variant="ghost" onClick={() => void alerts.refetch()}>Retry</Button></SettingsRow> : null}
        {alerts.data?.length === 0 ? <SettingsRow className="text-muted-foreground">No open alerts.</SettingsRow> : null}
        {alerts.data?.map((alert) => (
          <AlertRow
            key={alert.kind}
            alert={alert}
            dismissing={dismiss.isPending && dismiss.variables === alert.kind}
            onDismiss={() => dismiss.mutate(alert.kind, {
              onSuccess: () => toast('Alert dismissed'),
              onError: (error) => toast.error(mailProblem(error, 'The alert could not be dismissed.')),
            })}
          />
        ))}
      </div>
    </SettingsCard>
  )
}

/** "Mon, Dec 1, 2026 14:05" */
const when = (ms: number) => {
  const iso = new Date(ms).toISOString()
  return `${fullDate(iso)} ${timeOfDay(iso)}`
}

function AlertRow({ alert, dismissing, onDismiss }: { alert: AdminAlert; dismissing: boolean; onDismiss: () => void }) {
  const title = TITLES[alert.kind]
  return (
    <SettingsRow className="flex-nowrap">
      <div className="flex min-w-0 flex-1 flex-col gap-0.5">
        <span className="font-medium text-foreground">{title}</span>
        <span className="text-muted-foreground">{alert.message}</span>
        <span className="text-xs text-muted-foreground/70">
          Since <time dateTime={new Date(alert.created_at).toISOString()}>{when(alert.created_at)}</time>
          {' · '}Last seen <time dateTime={new Date(alert.updated_at).toISOString()}>{when(alert.updated_at)}</time>
        </span>
      </div>
      <Link to={alert.link} className={buttonVariants({ variant: 'outline', size: 'sm' })} aria-label={`Open: ${title}`}>
        Open
      </Link>
      <Button variant="outline" size="sm" disabled={dismissing} onClick={onDismiss} aria-label={`Dismiss: ${title}`}>
        {dismissing ? 'Dismissing…' : 'Dismiss'}
      </Button>
    </SettingsRow>
  )
}
