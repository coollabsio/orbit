import { type ReactNode, useState } from 'react'
import { Link } from 'react-router'
import { toast } from 'sonner'
import type { MailAdmin } from '@orbit/api/generated/types.gen'
import { confirmAction } from '@/components/common/confirmAction'
import { InfoTip } from '@/components/common/InfoTip'
import { SettingsCard } from '@/components/common/SettingsCard'
import { Badge } from '@/components/ui/badge'
import { Button } from '@/components/ui/button'
import { Input } from '@/components/ui/input'
import { Switch } from '@/components/ui/switch'
import { firstOpenServerStep, serverSteps, type ServerStepKey } from '@/features/admin/mailServerSetup'
import { useSetAdminMail, useSetMailHostname } from '@/features/mail/api/mutations'
import { useAdminMail, useMailProviders } from '@/features/mail/api/queries'
import { SettingsRow } from '@/features/settings/components/SettingsParts'
import { SetupStepRow, StepNote } from '@/features/settings/pages/mail/MailDomainRecords'
import { mailProblem } from '@/features/settings/pages/mail/mailSettingsLib'
import { GetCertificateButton, MailCertificateCard } from '@/features/admin/components/MailCertificateCard'
import { MailTestCard } from '@/features/admin/components/MailTestCard'
import { MailConnections } from '@/features/settings/pages/mail/MailProvidersPage'

/**
 * Admin → Mail → Server: the switches, the steps to receive mail on this server, the certificate and a test message. The
 * providers are on Admin → Mail → Providers, the send limits on the Limits page.
 */
export function AdminMailPage() {
  const admin = useAdminMail()
  const providers = useMailProviders('instance')
  const hasProviders = (providers.data?.providers.length ?? 0) > 0
  if (admin.isPending) return <SettingsCard title="Mail"><p role="status">Loading mail settings…</p></SettingsCard>
  if (admin.isError) {
    return <SettingsCard title="Mail"><p role="alert">{mailProblem(admin.error, 'Mail settings could not be loaded.')} <Button variant="ghost" onClick={() => void admin.refetch()}>Retry</Button></p></SettingsCard>
  }
  return (
    <>
      <DomainsCard admin={admin.data} />
      <ReceiveSetupCard admin={admin.data} hasProviders={hasProviders} refreshing={admin.isFetching} onRefresh={() => void admin.refetch()} />
      {admin.data.enabled ? <MailCertificateCard /> : null}
      <MailTestCard admin={admin.data} hasProviders={hasProviders} />
    </>
  )
}

/** Admin → Mail → Providers: the server's incoming providers and outgoing routes, which every workspace can use. */
export function AdminMailProvidersPage() {
  const admin = useAdminMail()
  // the host name fills the SPF of a direct route; the list itself does not wait for it
  return <MailConnections scope="instance" hostname={admin.data?.hostname} />
}

function DomainsCard({ admin }: { admin: MailAdmin }) {
  const save = useSetAdminMail()
  const enabled = admin.mail_enabled
  const toggle = (
    <Button
      type="button"
      variant={enabled ? 'outline' : 'default'}
      disabled={save.isPending}
      onClick={async () => {
        const confirmed = await confirmAction(enabled
          ? {
              title: 'Disable Mail?',
              description: 'Mail is hidden for everyone and the workspace mail API refuses. Mail for domains added before still arrives and shows again when you enable it.',
              confirmLabel: 'Disable',
              danger: true,
            }
          : {
              title: 'Enable Mail?',
              description: 'Every workspace gets the Mail app and its settings.',
              confirmLabel: 'Enable',
            })
        if (!confirmed) return
        save.mutate({ mail_enabled: !enabled }, {
          onSuccess: () => toast(enabled ? 'Mail is off' : 'Mail is on'),
          onError: (error) => toast.error(mailProblem(error, 'The setting could not be saved.')),
        })
      }}
    >
      {enabled ? 'Disable' : 'Enable'}
    </Button>
  )
  return (
    <SettingsCard
      title="Mail"
      description="Orbit receives and sends mail for the verified domains of each workspace, through its own SMTP listener or through a mail provider. Enabled: every workspace gets the Mail app and its settings. Disabled: Mail is hidden for everyone and the workspace mail API refuses. Mail for domains added before still arrives and shows again when you enable it."
      actions={toggle}
      flush
    >
      <div className="flex flex-col divide-y">
        <SettingsRow className="flex-nowrap">
          <span className="flex min-w-0 flex-1 items-center gap-1.5 text-[0.8125rem] font-medium text-foreground">
            Workspaces can add their own providers
            <InfoTip text="Owners and admins connect their own PostShiba, Cloudflare, Postmark, Mailgun, Resend or SES account, and their own send routes. Off: no new ones; existing ones keep working." />
          </span>
          <Switch
            aria-label="Workspaces can add their own providers"
            checked={admin.workspace_providers_enabled}
            disabled={save.isPending}
            onCheckedChange={(checked: boolean) => save.mutate({ workspace_providers_enabled: checked }, {
              onSuccess: () => toast(checked ? 'Workspaces can add their own providers' : 'Workspaces cannot add their own providers'),
              onError: (error) => toast.error(mailProblem(error, 'The setting could not be saved.')),
            })}
          />
        </SettingsRow>
        <SettingsRow>
          <div className="flex min-w-0 flex-1 flex-col gap-0.5 text-[0.8125rem]">
            <span className="font-medium text-foreground">Mode</span>
            <span className="text-xs text-muted-foreground">
              {admin.mode === 'relay'
                ? 'Relay: a trusted mail service receives the mail and sends it to Orbit, which uses its authentication results.'
                : 'Direct: the MX record points to Orbit, which checks SPF, DKIM and DMARC itself.'}
            </span>
          </div>
          <Badge variant="outline">{admin.mode === 'relay' ? 'Relay' : 'Direct'}</Badge>
        </SettingsRow>
      </div>
    </SettingsCard>
  )
}

/**
 * The steps to receive mail on this server's own MX, in task order. The first open step that is not done opens;
 * each step says what to do and, where Orbit can do it, has the button.
 */
function ReceiveSetupCard({ admin, hasProviders, refreshing, onRefresh }: { admin: MailAdmin; hasProviders: boolean; refreshing: boolean; onRefresh: () => void }) {
  const steps = serverSteps(admin, hasProviders)
  const firstOpen = firstOpenServerStep(steps)
  const [toggled, setToggled] = useState<Partial<Record<ServerStepKey, boolean>>>({})
  const isOpen = (key: ServerStepKey) => toggled[key] ?? key === firstOpen
  const done = steps.filter((step) => step.state === 'done').length
  const extras: Partial<Record<ServerStepKey, ReactNode>> = {
    mail: <EnableMailButton />,
    hostname: <HostnameForm admin={admin} />,
    certificate: admin.hostname ? <div><GetCertificateButton /></div> : null,
    domain: <div><Button variant="outline" size="sm" render={<Link to="/settings/mail/domains" />}>Open Mail domains</Button></div>,
  }
  return (
    <SettingsCard
      title="Receive mail on this server"
      description="The steps to make this server the MX of your domains. With an incoming provider (Admin → Mail → Providers) instead, only the domain step matters. With several servers, each one reports its own listener, certificate and client address."
      actions={(
        <>
          <span className="text-xs text-muted-foreground tabular-nums">{done} of {steps.length} done</span>
          <Button type="button" variant="outline" disabled={refreshing} onClick={onRefresh}>{refreshing ? 'Checking…' : 'Check again'}</Button>
        </>
      )}
      flush
    >
      <ol className="m-0 flex list-none flex-col divide-y p-0">
        {steps.map((step, index) => (
          <SetupStepRow
            key={step.key}
            step={step}
            index={index}
            open={isOpen(step.key)}
            onToggle={() => setToggled((value) => ({ ...value, [step.key]: !isOpen(step.key) }))}
            zone=""
            checked
            extra={(
              <>
                {step.fix ? <StepNote>{step.fix}</StepNote> : null}
                {step.state === 'done' && step.key !== 'hostname' ? null : extras[step.key]}
              </>
            )}
          />
        ))}
      </ol>
    </SettingsCard>
  )
}

function EnableMailButton() {
  const save = useSetAdminMail()
  return (
    <div>
      <Button
        type="button"
        size="sm"
        disabled={save.isPending}
        onClick={() => save.mutate({ mail_enabled: true }, {
          onSuccess: () => toast('Mail is on'),
          onError: (error) => toast.error(mailProblem(error, 'The setting could not be saved.')),
        })}
      >
        Enable Mail
      </Button>
    </div>
  )
}

const HOSTNAME_HELP = 'The SMTP greeting, the MX target of every domain, the name the certificate must cover and, for direct sending, the name of the sending address. Without it, Orbit cannot send directly.'

function HostnameForm({ admin }: { admin: MailAdmin }) {
  const save = useSetMailHostname()
  const [draft, setDraft] = useState(admin.hostname ?? '')
  // a name saved elsewhere (another admin, the other app) replaces a draft that was not edited
  const [savedName, setSavedName] = useState(admin.hostname ?? '')
  if (savedName !== (admin.hostname ?? '')) {
    setSavedName(admin.hostname ?? '')
    if (draft === savedName) setDraft(admin.hostname ?? '')
  }
  const fromEnvironment = admin.hostname_source === 'environment'
  const value = draft.trim().toLowerCase()
  const changed = value !== (admin.hostname ?? '')
  const submit = async () => {
    if (admin.hostname) {
      const confirmed = await confirmAction({
        title: value ? `Change the mail hostname to ${value}?` : 'Remove the mail hostname?',
        description: 'The MX record and the SPF record of every domain must point to the new name, and the certificate must cover it. Get a new certificate after the change. Other servers take the new name within a minute.',
        confirmLabel: value ? 'Change' : 'Remove',
        danger: true,
      })
      if (!confirmed) return
    }
    save.mutate(value || null, {
      onSuccess: (certificate) => {
        setDraft(certificate.hostname ?? '')
        toast(certificate.hostname ? `The mail hostname is ${certificate.hostname}` : 'The mail hostname is removed')
      },
      onError: (error) => toast.error(mailProblem(error, 'The mail hostname could not be saved.')),
    })
  }
  return (
    <div className="flex items-center gap-1.5 text-[0.8125rem]">
      {fromEnvironment
        ? <><code className="font-mono">{admin.hostname}</code><InfoTip text={`Set by ORBIT_MAIL_HOSTNAME. ${HOSTNAME_HELP}`} /></>
        : (
            <form
              className="flex items-center gap-2"
              onSubmit={(event) => {
                event.preventDefault()
                void submit()
              }}
            >
              <Input
                aria-label="Mail hostname"
                className="h-8 w-56 font-mono text-[0.8125rem]"
                placeholder="mx.example.com"
                value={draft}
                onChange={(event) => setDraft(event.target.value)}
                disabled={save.isPending}
              />
              <Button type="submit" size="sm" variant="outline" disabled={!changed || save.isPending}>Save</Button>
            </form>
          )}
    </div>
  )
}
