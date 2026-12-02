import { type ReactNode, useState } from 'react'
import { toast } from 'sonner'
import { CloseCircle, InfoCircle, TickCircle, Warning } from 'reicon-react'
import type { MailAdmin, PtrStatus } from '@orbit/api/generated/types.gen'
import { confirmAction } from '@/components/common/confirmAction'
import { InfoTip } from '@/components/common/InfoTip'
import { SettingsCard } from '@/components/common/SettingsCard'
import { Badge } from '@/components/ui/badge'
import { Button } from '@/components/ui/button'
import { Input } from '@/components/ui/input'
import { Dialog, DialogContent, DialogDescription, DialogFooter, DialogHeader, DialogTitle, DialogTrigger } from '@/components/ui/dialog'
import { Switch } from '@/components/ui/switch'
import { useSetAdminMail, useSetMailHostname } from '@/features/mail/api/mutations'
import { useAdminMail, useMailProviders } from '@/features/mail/api/queries'
import { SettingsRow } from '@/features/settings/components/SettingsParts'
import { dateTime, mailProblem } from '@/features/settings/pages/mail/mailSettingsLib'
import { GetCertificateButton, MailCertificateCard } from '@/features/admin/components/MailCertificateCard'
import { MailTestCard } from '@/features/admin/components/MailTestCard'
import { MailConnections } from '@/features/settings/pages/mail/MailProvidersPage'

type HealthState = 'ok' | 'warning' | 'error' | 'info'

interface HealthItem {
  label: string
  state: HealthState
  detail: ReactNode
  /** What to do about it; shown when the item is not OK. */
  fix?: ReactNode
  /** A button that fixes it from the dialog; shown when the item is not OK. */
  action?: ReactNode
}

const STATE_ICONS: Record<HealthState, typeof TickCircle> = { ok: TickCircle, warning: Warning, error: CloseCircle, info: InfoCircle }
const STATE_ICON_COLORS = 'text-muted-foreground group-data-[state=error]:text-destructive group-data-[state=ok]:text-emerald-600 group-data-[state=warning]:text-amber-600 dark:group-data-[state=ok]:text-emerald-400 dark:group-data-[state=warning]:text-amber-400'
const STATE_WORDS: Record<HealthState, string> = { ok: 'OK', warning: 'Warning', error: 'Problem', info: 'Note' }

/**
 * Admin → Mail → Server: the switches with the health button, the host name, the certificate and a test message. The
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
      <DomainsCard
        admin={admin.data}
        health={<HealthButton admin={admin.data} hasProviders={hasProviders} refreshing={admin.isFetching} onRefresh={() => void admin.refetch()} />}
      />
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

function DomainsCard({ admin, health }: { admin: MailAdmin; health: ReactNode }) {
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
      actions={<div className="flex items-center gap-2">{health}{toggle}</div>}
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
        <MailHostnameRow admin={admin} />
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

const HOSTNAME_HELP = 'The SMTP greeting, the MX target of every domain, the name the certificate must cover and, for direct sending, the name of the sending address. Without it, Orbit cannot send directly.'

function MailHostnameRow({ admin }: { admin: MailAdmin }) {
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
    <SettingsRow>
      <span className="flex min-w-0 flex-1 items-center gap-1.5 text-[0.8125rem] font-medium text-foreground">
        Mail hostname
        <InfoTip text={fromEnvironment ? `Set by ORBIT_MAIL_HOSTNAME. ${HOSTNAME_HELP}` : HOSTNAME_HELP} />
      </span>
      {fromEnvironment
        ? <code className="font-mono text-[0.8125rem]">{admin.hostname}</code>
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
    </SettingsRow>
  )
}

function ptrItem(ptr: PtrStatus, hostname: string | null | undefined): HealthItem {
  const label = 'Reverse DNS (PTR)'
  const addresses = ptr.addresses.map((address) => `${address.ip} → ${address.names.join(', ') || 'no PTR'}`).join('; ')
  switch (ptr.status) {
    case 'ok':
      return { label, state: 'ok', detail: `Every address of ${hostname} points back to it. ${addresses}` }
    case 'mismatch':
      return { label, state: 'warning', detail: addresses, fix: `Ask your hosting provider to set the PTR record of each address to ${hostname}.` }
    case 'no_address':
      return { label, state: 'error', detail: `${hostname} has no A or AAAA record.`, fix: `Add an A (and AAAA) record for ${hostname} with this server's public address.` }
    case 'unknown':
      return { label, state: 'warning', detail: 'The DNS lookup did not answer in time.', fix: 'Reload the page to look again. Check ORBIT_MAIL_DNS_RESOLVER if it keeps failing.' }
    case 'no_hostname':
      return { label, state: 'error', detail: 'No mail hostname.', fix: 'Set the mail hostname in the Mail card.' }
  }
}

function healthItems(admin: MailAdmin, hasProviders: boolean): HealthItem[] {
  // only directly sent mail leaves from this server's address, so only then do receivers check its PTR
  const ptr = admin.direct_sending ? ptrItem(admin.ptr, admin.hostname) : null
  if (!admin.enabled && hasProviders) {
    return [{
      label: 'Mail on this server',
      state: 'info',
      detail: 'Mail arrives through providers. The SMTP listener is off, so port 25 and the certificate do not matter here.',
    }, ...(ptr ? [ptr] : [])]
  }
  if (!admin.enabled) {
    return [{
      label: 'Mail on this server',
      state: 'info',
      detail: 'The SMTP listener is off.',
      fix: 'Add an incoming provider in Admin → Mail → Providers (no port 25 needed), or set ORBIT_MAIL_ENABLED=true and restart Orbit. See the operations guide.',
    }, ...(ptr ? [ptr] : [])]
  }
  const { listener } = admin
  const items: HealthItem[] = [
    listener.running
      ? { label: 'Listener', state: 'ok', detail: `Accepts connections on ${listener.address ?? 'its port'}.` }
      : { label: 'Listener', state: 'error', detail: 'Not running.', fix: 'Read the server log. The address may be in use: check ORBIT_MAIL_SMTP_BIND and ORBIT_MAIL_SMTP_PORT.' },
  ]
  if (!admin.hostname) {
    items.push({ label: 'Mail hostname', state: 'error', detail: 'None is set. The listener greets with the host of Orbit\'s address, and domains have no MX target.', fix: 'Set the mail hostname in the Mail card, for example mx.example.com, with an A record to this server.' })
  }
  const cert = listener.cert
  if (!cert) {
    items.push(admin.mode === 'direct'
      ? { label: 'Certificate', state: 'error', detail: 'No certificate is loaded.', fix: 'Get one here or in the Certificate card. Behind Coolify or Traefik, connect Cloudflare in the Certificate card first: the HTTP check cannot reach Orbit there. Or set ORBIT_MAIL_TLS_CERT and ORBIT_MAIL_TLS_KEY to PEM files that UID 65532 can read.', action: <GetCertificateButton /> }
      : { label: 'Certificate', state: 'info', detail: 'None: Orbit offers no STARTTLS. That is fine when the relay is on a private network.', fix: 'Optional in relay mode: get one here or in the Certificate card, or set ORBIT_MAIL_TLS_CERT and ORBIT_MAIL_TLS_KEY.', action: <GetCertificateButton /> })
  } else if (!cert.covers_hostname) {
    items.push({ label: 'Certificate', state: 'error', detail: `Names ${cert.names.join(', ')}, not ${admin.hostname}.`, fix: `Get a certificate for ${admin.hostname} here or in the Certificate card, or with certbot for the files. Orbit loads a new certificate within a minute.`, action: <GetCertificateButton /> })
  } else if (cert.expires_soon) {
    items.push({ label: 'Certificate', state: 'warning', detail: `Expires ${dateTime(cert.expires_at)}.`, fix: 'Renew it here or in the Certificate card, or renew the files. Orbit loads the new certificate within a minute, without a restart.', action: <GetCertificateButton /> })
  } else {
    items.push({ label: 'Certificate', state: 'ok', detail: `Covers ${admin.hostname}, expires ${dateTime(cert.expires_at)}.` })
  }
  if (listener.bridge_peers > 0) {
    items.push({
      label: 'Client address',
      state: 'error',
      detail: `${listener.bridge_peers} ${listener.bridge_peers === 1 ? 'connection' : 'connections'} came from a Docker bridge address, so the real client address is lost.`,
      fix: 'Tests sent from Orbit or this server always show this: ignore them. For real senders, turn on IPv6 on Orbit\'s Docker network. Behind a load balancer, use PROXY protocol v2 and ORBIT_MAIL_PROXY_CIDRS.',
    })
  } else if (listener.loopback_peers > 0) {
    items.push({
      label: 'Client address',
      state: 'error',
      detail: `${listener.loopback_peers} ${listener.loopback_peers === 1 ? 'connection' : 'connections'} came from 127.0.0.1 or ::1 without a PROXY header, so the real client address is lost.`,
      fix: 'A proxy on this host (Traefik, HAProxy, nginx) forwards port 25 to Orbit and hides the sender. SPF then checks the wrong address. Make the proxy send PROXY protocol v2 and set ORBIT_MAIL_PROXY_CIDRS=127.0.0.1/32,::1/128, or publish port 25 to Orbit directly. A test message sent from this host itself also shows here.',
    })
  } else if (listener.last_peer_ip) {
    items.push({ label: 'Client address', state: 'ok', detail: `The last client was ${listener.last_peer_ip}.` })
  } else {
    items.push({ label: 'Client address', state: 'info', detail: 'No client has connected since the start.', fix: 'Send a test message below to check it.' })
  }
  items.push(ptr ?? { label: 'Reverse DNS (PTR)', state: 'info', detail: 'Not needed: no outgoing provider sends directly from this server.' })
  return items
}

const STATE_ORDER: HealthState[] = ['error', 'warning', 'info', 'ok']

/** The header button shows the worst state; the dialog lists every check. */
function HealthButton({ admin, hasProviders, refreshing, onRefresh }: { admin: MailAdmin; hasProviders: boolean; refreshing: boolean; onRefresh: () => void }) {
  const items = healthItems(admin, hasProviders)
  const worst = STATE_ORDER.find((state) => items.some((item) => item.state === state)) ?? 'ok'
  const WorstIcon = STATE_ICONS[worst]
  return (
    <Dialog>
      <DialogTrigger render={<Button type="button" variant="outline" data-state={worst} className="group" />}>
        <WorstIcon aria-hidden className={STATE_ICON_COLORS} />
        Health
        <span className="sr-only">: {STATE_WORDS[worst]}</span>
      </DialogTrigger>
      <DialogContent className="sm:max-w-lg">
        <DialogHeader>
          <DialogTitle>Health</DialogTitle>
          <DialogDescription>This server's listener, certificate, client address and reverse DNS. With several servers, each one reports its own.</DialogDescription>
        </DialogHeader>
        <ul className="-mx-4 my-0 flex list-none flex-col divide-y border-t p-0">
          {items.map((item) => {
            const Icon = STATE_ICONS[item.state]
            return (
              <li key={item.label} data-slot="health-item" data-state={item.state} className="group flex items-start gap-3 px-4 py-3">
                <Icon aria-hidden className={`mt-0.5 size-4.5 shrink-0 ${STATE_ICON_COLORS}`} />
                <div className="flex min-w-0 flex-1 flex-col gap-0.5 text-[0.8125rem]">
                  <span className="font-medium text-foreground">
                    {item.label}
                    <span className="sr-only">: {STATE_WORDS[item.state]}</span>
                  </span>
                  <span className="text-xs break-words text-muted-foreground">{item.detail}</span>
                  {item.fix && item.state !== 'ok' ? <span className="text-xs text-foreground">{item.fix}</span> : null}
                  {item.action && item.state !== 'ok' ? <div className="mt-1.5">{item.action}</div> : null}
                </div>
              </li>
            )
          })}
        </ul>
        <DialogFooter>
          <Button type="button" variant="outline" disabled={refreshing} onClick={onRefresh}>{refreshing ? 'Checking…' : 'Check again'}</Button>
        </DialogFooter>
      </DialogContent>
    </Dialog>
  )
}
