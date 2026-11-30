import { useId, useState, type FormEvent, type ReactNode } from 'react'
import { toast } from 'sonner'
import type { MailCertificate, MailCertificateMethod } from '@orbit/api/generated/types.gen'
import { confirmAction } from '@/components/common/confirmAction'
import { InfoTip } from '@/components/common/InfoTip'
import { Modal } from '@/components/common/Modal'
import { SettingsCard } from '@/components/common/SettingsCard'
import { Badge } from '@/components/ui/badge'
import { Button } from '@/components/ui/button'
import { DialogClose, DialogFooter } from '@/components/ui/dialog'
import { Field, FieldLabel } from '@/components/ui/field'
import { Input } from '@/components/ui/input'
import { Spinner } from '@/components/ui/spinner'
import {
  useCancelMailCertificateOrder,
  useClearMailDnsProvider,
  useSetMailDnsProvider,
  useStartMailCertificate,
  useVerifyMailCertificate,
} from '@/features/mail/api/mutations'
import { useMailCertificate } from '@/features/mail/api/queries'
import { SettingsRow } from '@/features/settings/components/SettingsParts'
import { CopyButton } from '@/features/settings/pages/mail/MailDomainRecords'
import { dateTime, mailProblem } from '@/features/settings/pages/mail/mailSettingsLib'

const METHOD_WORDS: Record<MailCertificateMethod, string> = { http: 'HTTP check', dns: 'DNS record' }

function Row({ label, tip, children }: { label: string; tip?: string; children: ReactNode }) {
  return (
    <SettingsRow>
      <span className="flex min-w-0 flex-1 items-center gap-1.5 text-[0.8125rem] font-medium text-foreground">
        {label}
        {tip ? <InfoTip text={tip} /> : null}
      </span>
      <span className="min-w-0 text-right text-[0.8125rem] break-words text-muted-foreground">{children}</span>
    </SettingsRow>
  )
}

/**
 * **Certificate**: the SMTP listener's certificate for `STARTTLS`. Orbit gets one from Let's Encrypt for the mail
 * hostname: with a connected Cloudflare token, through a TXT record that Orbit adds itself; else an HTTP check
 * through the reverse proxy, with a TXT record the admin adds as the fallback. Files from
 * `ORBIT_MAIL_TLS_CERT` / `ORBIT_MAIL_TLS_KEY` win and make this card read only.
 */
export function MailCertificateCard() {
  const certificate = useMailCertificate()
  const description = 'The certificate the SMTP listener offers for STARTTLS. Orbit gets it from Let’s Encrypt for the mail hostname and renews it automatically: through Cloudflare when it is connected, else with the HTTP check. Every server of a cluster loads it within a minute.'
  if (certificate.isPending) return <SettingsCard title="Certificate" description={description}><p role="status" className="m-0 text-[0.8125rem]">Loading the certificate…</p></SettingsCard>
  if (certificate.isError) {
    return (
      <SettingsCard title="Certificate" description={description}>
        <p role="alert" className="m-0 text-[0.8125rem]">{mailProblem(certificate.error, 'The certificate could not be loaded.')} <Button variant="ghost" onClick={() => void certificate.refetch()}>Retry</Button></p>
      </SettingsCard>
    )
  }
  return <CertificateBody certificate={certificate.data} description={description} />
}

const requestCallbacks = {
  onSuccess: (next: MailCertificate) => {
    if (next.last_error) toast.error('No certificate. See the error in the Certificate card.')
    else if (next.pending && next.dns_provider) toast('Cloudflare and Let’s Encrypt are still checking')
    else if (next.pending?.method === 'dns') toast('Add the TXT record, then verify it')
    else toast('Certificate loaded')
  },
  onError: (error: unknown) => toast.error(mailProblem(error, 'The certificate could not be requested.')),
}

/**
 * The Health dialog's shortcut to the card's request: through Cloudflare when it is connected, else the HTTP check.
 * Hidden when the files from the environment win, when there is no hostname, or while a DNS request runs (the card
 * shows that step).
 */
export function GetCertificateButton() {
  const certificate = useMailCertificate()
  const start = useStartMailCertificate()
  const data = certificate.data
  if (!data || data.source === 'environment' || !data.hostname || data.pending?.method === 'dns') return null
  return (
    <Button type="button" size="sm" variant="outline" disabled={start.isPending} onClick={() => start.mutate(data.dns_provider ? 'dns' : 'http', requestCallbacks)}>
      {start.isPending ? <><Spinner /> Getting a certificate…</> : data.active ? 'Renew now' : 'Get certificate'}
    </Button>
  )
}

function CertificateBody({ certificate, description }: { certificate: MailCertificate; description: string }) {
  const start = useStartMailCertificate()
  const verify = useVerifyMailCertificate()
  const cancel = useCancelMailCertificateOrder()
  const busy = start.isPending || verify.isPending || cancel.isPending
  const { active, pending, hostname, dns_provider: provider } = certificate
  const fromEnvironment = certificate.source === 'environment'
  const request = (method: MailCertificateMethod) => start.mutate(method, requestCallbacks)
  const primary: MailCertificateMethod = provider ? 'dns' : 'http'
  const actions = fromEnvironment || !hostname || pending?.method === 'dns' ? null : (
    <>
      {provider ? null : <Button type="button" variant="outline" disabled={busy} onClick={() => request('dns')}>Use a DNS record</Button>}
      <Button type="button" disabled={busy} onClick={() => request(primary)}>
        {start.isPending && start.variables === primary ? <><Spinner /> Getting a certificate…</> : active ? 'Renew now' : 'Get certificate'}
      </Button>
    </>
  )

  return (
    <SettingsCard title="Certificate" description={description} actions={actions} flush>
      <div className="flex flex-col divide-y">
        {fromEnvironment ? (
          <SettingsRow>
            <p className="m-0 text-[0.8125rem] text-muted-foreground">
              From the files in ORBIT_MAIL_TLS_CERT and ORBIT_MAIL_TLS_KEY. Orbit loads new files within a minute. Remove both settings to let Orbit get the certificate.
            </p>
          </SettingsRow>
        ) : !hostname ? (
          <SettingsRow>
            <p className="m-0 text-[0.8125rem] text-muted-foreground">Set ORBIT_MAIL_HOSTNAME and restart Orbit to get a certificate.</p>
          </SettingsRow>
        ) : null}
        {active ? (
          <>
            <Row label="Names">
              {active.names.join(', ')}
              {active.covers_hostname ? null : <Badge variant="destructive" className="ml-2">Not {hostname}</Badge>}
            </Row>
            <Row label="Expires">{dateTime(active.not_after)}</Row>
            {active.method ? (
              <Row label="Checked with" tip="How Let’s Encrypt checked that this server owns the name. Automatic renewal goes through Cloudflare when it is connected, else it uses the HTTP check.">
                {METHOD_WORDS[active.method]}{active.issued_at ? `, ${dateTime(active.issued_at)}` : ''}
              </Row>
            ) : null}
            {certificate.renew_after ? <Row label="Renews after">{dateTime(certificate.renew_after)}</Row> : null}
          </>
        ) : !fromEnvironment && hostname ? (
          <SettingsRow>
            <p className="m-0 text-[0.8125rem] text-muted-foreground">
              No certificate yet, so the listener offers no STARTTLS.
              <InfoTip text={`The HTTP check needs port 80 of ${hostname} to reach the reverse proxy, which sends /.well-known/acme-challenge/ to Orbit. Behind Coolify or Traefik, the proxy keeps that path for its own certificates, so connect Cloudflare or use a DNS record: you add a TXT record once, and again for each renewal.`} />
            </p>
          </SettingsRow>
        ) : null}
        {!fromEnvironment && hostname ? <DnsProviderRow certificate={certificate} /> : null}
        {pending?.method === 'dns' && provider && !start.isPending ? (
          <SettingsRow><p role="status" className="m-0 text-[0.8125rem] text-muted-foreground">Orbit added the TXT record at Cloudflare, and Let’s Encrypt is checking {hostname}.</p></SettingsRow>
        ) : null}
        {pending?.method === 'dns' && !provider && pending.dns_name && pending.dns_value ? (
          <DnsStep
            name={pending.dns_name}
            value={pending.dns_value}
            busy={busy}
            verifying={verify.isPending}
            onVerify={() => verify.mutate(undefined, {
              onSuccess: (next) => (next.last_error ? toast.error('No certificate. See the error in the card.') : toast('Certificate loaded')),
              onError: (error) => toast.error(mailProblem(error, 'The record could not be verified.')),
            })}
            onCancel={() => cancel.mutate(undefined, { onError: (error) => toast.error(mailProblem(error, 'The request could not be cancelled.')) })}
          />
        ) : null}
        {pending?.method === 'http' && !start.isPending ? (
          <SettingsRow><p role="status" className="m-0 text-[0.8125rem] text-muted-foreground">Let’s Encrypt is checking {hostname} over HTTP.</p></SettingsRow>
        ) : null}
        {certificate.last_error ? (
          <SettingsRow>
            <div className="flex min-w-0 flex-1 flex-col gap-1 text-[0.8125rem]">
              <p role="alert" className="m-0 text-destructive">
                The last request failed{certificate.last_attempt_at ? ` (${dateTime(certificate.last_attempt_at)})` : ''}: {certificate.last_error}
              </p>
              <p className="m-0 text-muted-foreground">
                {provider ? 'Check that the Cloudflare token can edit the DNS records of the zone.' : `Check that port 80 of ${hostname} reaches the reverse proxy, or use a DNS record.`}
              </p>
            </div>
          </SettingsRow>
        ) : null}
      </div>
    </SettingsCard>
  )
}

/** Cloudflare: connect a token (the dialog) or remove it. */
function DnsProviderRow({ certificate }: { certificate: MailCertificate }) {
  const clear = useClearMailDnsProvider()
  const [connecting, setConnecting] = useState(false)
  const provider = certificate.dns_provider
  const remove = async () => {
    const confirmed = await confirmAction({
      title: 'Remove the Cloudflare token?',
      description: 'Orbit then renews the certificate with the HTTP check.',
      confirmLabel: 'Remove',
      danger: true,
    })
    if (!confirmed) return
    clear.mutate(undefined, {
      onSuccess: () => toast('Cloudflare token removed'),
      onError: (error) => toast.error(mailProblem(error, 'The token could not be removed.')),
    })
  }
  return (
    <Row label="DNS provider" tip="With a Cloudflare API token, Orbit adds the TXT record of the DNS check itself, for each renewal too. This works behind any proxy and without port 80.">
      {provider ? (
        <span className="inline-flex items-center gap-2">
          Cloudflare · {provider.zone_name ?? provider.zone_id}
          <Button type="button" size="sm" variant="ghost" disabled={clear.isPending} onClick={() => void remove()}>Remove</Button>
        </span>
      ) : (
        <Button type="button" size="sm" variant="outline" onClick={() => setConnecting(true)}>Connect Cloudflare</Button>
      )}
      {connecting ? <CloudflareDialog onClose={() => setConnecting(false)} /> : null}
    </Row>
  )
}

function CloudflareDialog({ onClose }: { onClose: () => void }) {
  const ids = useId()
  const save = useSetMailDnsProvider()
  const [zoneId, setZoneId] = useState('')
  const [token, setToken] = useState('')
  const ready = zoneId.trim() !== '' && token.trim() !== ''

  function submit(event: FormEvent) {
    event.preventDefault()
    if (save.isPending || !ready) return
    save.mutate(
      { provider: 'cloudflare', zone_id: zoneId.trim(), api_token: token.trim() },
      { onSuccess: () => { toast('Cloudflare connected'); onClose() } },
    )
  }

  return (
    <Modal
      title="Connect Cloudflare"
      description="Orbit adds the TXT record for Let’s Encrypt itself, gets the certificate and renews it."
      onClose={onClose}
      dismissible={!save.isPending}
    >
      <form className="grid gap-4" onSubmit={submit}>
        <Field>
          <FieldLabel htmlFor={`${ids}-zone`}>
            Zone ID
            <InfoTip text="In Cloudflare, open the zone of the mail hostname. The Overview page shows the Zone ID under API." />
          </FieldLabel>
          <Input id={`${ids}-zone`} autoComplete="off" spellCheck={false} placeholder="32 characters, 0–9 and a–f" value={zoneId} onChange={(event) => setZoneId(event.target.value)} />
        </Field>
        <Field>
          <FieldLabel htmlFor={`${ids}-token`}>
            API token
            <InfoTip text="In Cloudflare, open My Profile → API Tokens and create a token with the permission Zone → DNS → Edit, for this zone only. Orbit checks it, stores it encrypted and never shows it again." />
          </FieldLabel>
          <Input id={`${ids}-token`} type="password" autoComplete="off" value={token} onChange={(event) => setToken(event.target.value)} />
        </Field>
        <a className="text-[0.8125rem] underline" href="https://dash.cloudflare.com/profile/api-tokens" target="_blank" rel="noreferrer">Open the API tokens page in Cloudflare</a>
        {save.error ? <p role="alert" className="m-0 text-sm text-destructive">{mailProblem(save.error, 'Cloudflare was not connected.')}</p> : null}
        <DialogFooter>
          <DialogClose render={<Button type="button" variant="outline" />}>Cancel</DialogClose>
          <Button type="submit" disabled={save.isPending || !ready}>{save.isPending ? <><Spinner /> Checking…</> : 'Connect'}</Button>
        </DialogFooter>
      </form>
    </Modal>
  )
}

function DnsStep({ name, value, busy, verifying, onVerify, onCancel }: {
  name: string
  value: string
  busy: boolean
  verifying: boolean
  onVerify: () => void
  onCancel: () => void
}) {
  return (
    <div className="flex flex-col gap-3 px-4 py-3 text-[0.8125rem]" data-slot="certificate-dns-step">
      <p className="m-0 text-foreground">
        Add this TXT record at your DNS provider, then click Verify.
        <InfoTip text="Orbit looks the record up before it asks Let’s Encrypt, so a record that is not visible yet does not use up the check. DNS can take a few minutes. You can delete the record once the certificate is loaded." />
      </p>
      <dl className="m-0 grid grid-cols-[auto_minmax(0,1fr)_auto] items-center gap-x-3 gap-y-1">
        <dt className="text-muted-foreground">Name</dt>
        <dd className="m-0 font-mono text-xs break-all">{name}</dd>
        <dd className="m-0"><CopyButton text={name} label="Name" /></dd>
        <dt className="text-muted-foreground">Type</dt>
        <dd className="m-0 font-mono text-xs">TXT</dd>
        <dd className="m-0" />
        <dt className="text-muted-foreground">Value</dt>
        <dd className="m-0 font-mono text-xs break-all">{value}</dd>
        <dd className="m-0"><CopyButton text={value} label="Value" /></dd>
      </dl>
      <div className="flex flex-wrap gap-2">
        <Button type="button" disabled={busy} onClick={onVerify}>{verifying ? <><Spinner /> Verifying…</> : 'Verify'}</Button>
        <Button type="button" variant="outline" disabled={busy} onClick={onCancel}>Cancel</Button>
      </div>
    </div>
  )
}
