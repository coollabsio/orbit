import { router } from 'expo-router'
import { type ReactNode, useState } from 'react'
import { View } from 'react-native'
import * as WebBrowser from 'expo-web-browser'

import type { MailAuthResult, MailCertificateMethod } from '@orbit/api/generated/types.gen'
import { CopyButton, SetupStepRow, StepNote } from '../../../../../components/settings/mail/DomainRecords'
import { ConfirmDialog, Dialog, type ConfirmRequest } from '../../../../../components/settings/Dialog'
import { AdminShell, Badge, type BadgeTone, Note, OptionHint, OptionText, Select, SettingsCard, SettingsRow, Toggle } from '../../../../../components/settings/Shell'
import { firstOpenServerStep, type MailAdmin, type MailCertificate, type MailTestAddress, type MailTestResult, serverSteps, type ServerStepKey } from '../../../../../data/admin-mail-api'
import { timeOfDay } from '../../../../../data/format'
import { dateTime, mailProblem } from '../../../../../data/mail-settings'
import { useAdminMail, useCertificateWrites, useCreateTestAddress, useMailCertificate, useSetAdminMail, useSetMailHostname, useTestAddress } from '../../../../../hooks/admin-mail'
import { useMailProviders } from '../../../../../hooks/mail-domains'
import { useTheme } from '../../../../../theme'
import { Button, Input, LabelTip, Spinner, Text } from '../../../../../ui'

/** A result line under a card's rows: the web shows these as toasts. */
type Notice = { text: string; error?: boolean } | null

/**
 * The web's Admin → Mail → Server: the switches, the steps to receive mail on this server, the certificate and a test
 * message. The providers are on Admin → Mail → Providers, the send limits on the Limits page.
 */
export default function AdminMailScreen() {
  const admin = useAdminMail()
  const providers = useMailProviders('instance')
  const hasProviders = (providers.data?.providers.length ?? 0) > 0
  return (
    <AdminShell onRefresh={() => Promise.all([admin.refetch(), providers.refetch()])}>
      {admin.isPending ? <SettingsCard title="Mail"><Note loading>Loading mail settings…</Note></SettingsCard> : null}
      {admin.isError ? (
        <SettingsCard title="Mail">
          <View className="flex-row flex-wrap items-center gap-2">
            <Note error>{mailProblem(admin.error, 'Mail settings could not be loaded.')}</Note>
            <Button label="Retry" variant="ghost" onPress={() => void admin.refetch()} />
          </View>
        </SettingsCard>
      ) : null}
      {admin.data ? (
        <>
          <DomainsCard admin={admin.data} />
          <ReceiveSetupCard admin={admin.data} hasProviders={hasProviders} refreshing={admin.isFetching} onRefresh={() => void admin.refetch()} />
          {admin.data.enabled ? <CertificateCard /> : null}
          <TestCard admin={admin.data} hasProviders={hasProviders} />
        </>
      ) : null}
    </AdminShell>
  )
}

function DomainsCard({ admin }: { admin: MailAdmin }) {
  const save = useSetAdminMail()
  const [confirm, setConfirm] = useState<ConfirmRequest | null>(null)
  const [notice, setNotice] = useState<Notice>(null)
  const enabled = admin.mail_enabled
  const saveSwitch = (body: Parameters<typeof save.mutate>[0], done: string) => {
    setNotice(null)
    save.mutate(body, {
      onSuccess: () => setNotice({ text: done }),
      onError: (error) => setNotice({ text: mailProblem(error, 'The setting could not be saved.'), error: true }),
    })
  }
  const toggle = () =>
    setConfirm(enabled
      ? {
          title: 'Disable Mail?',
          description: 'Mail is hidden for everyone and the workspace mail API refuses. Mail for domains added before still arrives and shows again when you enable it.',
          confirmLabel: 'Disable',
          danger: true,
          onConfirm: () => saveSwitch({ mail_enabled: false }, 'Mail is off'),
        }
      : {
          title: 'Enable Mail?',
          description: 'Every workspace gets the Mail app and its settings.',
          confirmLabel: 'Enable',
          onConfirm: () => saveSwitch({ mail_enabled: true }, 'Mail is on'),
        })

  return (
    <SettingsCard
      title="Mail"
      description="Orbit receives and sends mail for the verified domains of each workspace, through its own SMTP listener or through a mail provider. Enabled: every workspace gets the Mail app and its settings. Disabled: Mail is hidden for everyone and the workspace mail API refuses. Mail for domains added before still arrives and shows again when you enable it."
      actions={<Button label={enabled ? 'Disable' : 'Enable'} variant={enabled ? 'outline' : 'primary'} disabled={save.isPending} onPress={toggle} />}
      flush
    >
      <SettingsRow first>
        <OptionText
          title="Workspaces can add their own providers"
          help="Owners and admins connect their own PostShiba, Cloudflare, Postmark, Mailgun, Resend or SES account, and their own send routes. Off: no new ones; existing ones keep working."
        />
        <Toggle
          label="Workspaces can add their own providers"
          value={admin.workspace_providers_enabled}
          disabled={save.isPending}
          onChange={(checked) => saveSwitch({ workspace_providers_enabled: checked }, checked ? 'Workspaces can add their own providers' : 'Workspaces cannot add their own providers')}
        />
      </SettingsRow>
      <SettingsRow>
        <OptionText title="Mode">
          <OptionHint>
            {admin.mode === 'relay'
              ? 'Relay: a trusted mail service receives the mail and sends it to Orbit, which uses its authentication results.'
              : 'Direct: the MX record points to Orbit, which checks SPF, DKIM and DMARC itself.'}
          </OptionHint>
        </OptionText>
        <Badge label={admin.mode === 'relay' ? 'Relay' : 'Direct'} tone="outline" />
      </SettingsRow>
      {notice ? <SettingsRow><Note error={notice.error}>{notice.text}</Note></SettingsRow> : null}
      <ConfirmDialog request={confirm} onClose={() => setConfirm(null)} />
    </SettingsCard>
  )
}

/**
 * The steps to receive mail on this server's own MX, in task order. The first open step that is not done opens;
 * each step says what to do and, where Orbit can do it, has the button.
 */
function ReceiveSetupCard({ admin, hasProviders, refreshing, onRefresh }: { admin: MailAdmin; hasProviders: boolean; refreshing: boolean; onRefresh: () => void }) {
  const [confirm, setConfirm] = useState<ConfirmRequest | null>(null)
  const [notice, setNotice] = useState<Notice>(null)
  const steps = serverSteps(admin, hasProviders)
  const firstOpen = firstOpenServerStep(steps)
  const [toggled, setToggled] = useState<Partial<Record<ServerStepKey, boolean>>>({})
  const isOpen = (key: ServerStepKey) => toggled[key] ?? key === firstOpen
  const done = steps.filter((step) => step.state === 'done').length
  const extras: Partial<Record<ServerStepKey, ReactNode>> = {
    mail: <EnableMailButton setNotice={setNotice} />,
    hostname: <HostnameForm admin={admin} setConfirm={setConfirm} setNotice={setNotice} />,
    certificate: admin.hostname ? <GetCertificateButton /> : null,
    domain: <View className="items-start"><Button label="Open Mail domains" size="sm" variant="outline" onPress={() => router.push('/settings/mail/domains')} /></View>,
  }
  return (
    <SettingsCard
      title="Receive mail on this server"
      description="The steps to make this server the MX of your domains. With an incoming provider (Admin → Mail → Providers) instead, only the domain step matters. With several servers, each one reports its own listener, certificate and client address."
      actions={
        <>
          <Text className="text-[12px] text-muted-foreground tabular-nums">{done} of {steps.length} done</Text>
          <Button label={refreshing ? 'Checking…' : 'Check again'} variant="outline" disabled={refreshing} onPress={onRefresh} />
        </>
      }
      flush
    >
      {steps.map((step, index) => (
        <SetupStepRow
          key={step.key}
          first={index === 0}
          step={step}
          index={index}
          open={isOpen(step.key)}
          onToggle={() => setToggled((value) => ({ ...value, [step.key]: !isOpen(step.key) }))}
          zone=""
          checked
          extra={
            <>
              {step.fix ? <StepNote>{step.fix}</StepNote> : null}
              {step.state === 'done' && step.key !== 'hostname' ? null : extras[step.key]}
            </>
          }
        />
      ))}
      {notice ? <SettingsRow><Note error={notice.error}>{notice.text}</Note></SettingsRow> : null}
      <ConfirmDialog request={confirm} onClose={() => setConfirm(null)} />
    </SettingsCard>
  )
}

function EnableMailButton({ setNotice }: { setNotice: (notice: Notice) => void }) {
  const save = useSetAdminMail()
  return (
    <View className="items-start">
      <Button
        label="Enable Mail"
        size="sm"
        disabled={save.isPending}
        onPress={() => {
          setNotice(null)
          save.mutate({ mail_enabled: true }, {
            onSuccess: () => setNotice({ text: 'Mail is on' }),
            onError: (error) => setNotice({ text: mailProblem(error, 'The setting could not be saved.'), error: true }),
          })
        }}
      />
    </View>
  )
}

const HOSTNAME_HELP = 'The SMTP greeting, the MX target of every domain, the name the certificate must cover and, for direct sending, the name of the sending address. Without it, Orbit cannot send directly.'

function HostnameForm({ admin, setConfirm, setNotice }: { admin: MailAdmin; setConfirm: (request: ConfirmRequest) => void; setNotice: (notice: Notice) => void }) {
  const save = useSetMailHostname()
  const [draft, setDraft] = useState(admin.hostname ?? '')
  // a name saved elsewhere (another admin, the other app) replaces a draft that was not edited
  const [savedName, setSavedName] = useState(admin.hostname ?? '')
  if (savedName !== (admin.hostname ?? '')) {
    setSavedName(admin.hostname ?? '')
    if (draft === savedName) setDraft(admin.hostname ?? '')
  }
  const value = draft.trim().toLowerCase()
  const changed = value !== (admin.hostname ?? '')
  if (admin.hostname_source === 'environment') {
    return <LabelTip label={admin.hostname ?? ''} text={`Set by ORBIT_MAIL_HOSTNAME. ${HOSTNAME_HELP}`} className="font-mono text-[13px]" />
  }
  const store = () => {
    setNotice(null)
    save.mutate(value || null, {
      onSuccess: (certificate) => {
        setDraft(certificate.hostname ?? '')
        setNotice({ text: certificate.hostname ? `The mail hostname is ${certificate.hostname}` : 'The mail hostname is removed' })
      },
      onError: (error) => setNotice({ text: mailProblem(error, 'The mail hostname could not be saved.'), error: true }),
    })
  }
  const submit = () =>
    admin.hostname
      ? setConfirm({
          title: value ? `Change the mail hostname to ${value}?` : 'Remove the mail hostname?',
          description: 'The MX record and the SPF record of every domain must point to the new name, and the certificate must cover it. Get a new certificate after the change. Other servers take the new name within a minute.',
          confirmLabel: value ? 'Change' : 'Remove',
          danger: true,
          onConfirm: store,
        })
      : store()
  return (
    <Input
      accessibilityLabel="Mail hostname"
      autoCapitalize="none"
      autoCorrect={false}
      keyboardType="url"
      placeholder="mx.example.com"
      value={draft}
      onChangeText={setDraft}
      editable={!save.isPending}
      onSubmitEditing={() => changed && submit()}
      accessory={<Button label="Save" variant="outline" disabled={!changed || save.isPending} onPress={submit} />}
    />
  )
}

/**
 * The certificate step's shortcut to the card's request: through Cloudflare when it is connected, else the HTTP check.
 * Hidden when the files from the environment win, when there is no hostname, or while a DNS request runs (the card
 * shows that step).
 */
function GetCertificateButton() {
  const certificate = useMailCertificate()
  const { start } = useCertificateWrites()
  const [notice, setNotice] = useState<Notice>(null)
  const data = certificate.data
  if (!data || data.source === 'environment' || !data.hostname || data.pending?.method === 'dns') return null
  const request = () => {
    setNotice(null)
    start.mutate(data.dns_provider ? 'dns' : 'http', {
      onSuccess: (next) => setNotice(requestResult(next)),
      onError: (error) => setNotice({ text: mailProblem(error, 'The certificate could not be requested.'), error: true }),
    })
  }
  return (
    <View className="mt-1.5 items-start gap-1.5">
      <Button
        label={start.isPending ? 'Getting a certificate…' : data.active ? 'Renew now' : 'Get certificate'}
        size="sm"
        variant="outline"
        loading={start.isPending}
        disabled={start.isPending}
        onPress={request}
      />
      {notice ? <Note error={notice.error}>{notice.text}</Note> : null}
    </View>
  )
}

const CERTIFICATE_DESCRIPTION =
  'The certificate the SMTP listener offers for STARTTLS. Orbit gets it from Let’s Encrypt for the mail hostname and renews it automatically: through Cloudflare when it is connected, else with the HTTP check. Every server of a cluster loads it within a minute.'

/** The line under the card or the certificate step after a request: the web shows it as a toast. */
function requestResult(next: MailCertificate): Notice {
  if (next.last_error) return { text: 'No certificate. See the error in the Certificate card.', error: true }
  if (next.pending && next.dns_provider) return { text: 'Cloudflare and Let’s Encrypt are still checking' }
  if (next.pending?.method === 'dns') return { text: 'Add the TXT record, then verify it' }
  return { text: 'Certificate loaded' }
}

const METHOD_WORDS: Record<MailCertificateMethod, string> = { http: 'HTTP check', dns: 'DNS record' }

/**
 * **Certificate**: Orbit gets one from Let's Encrypt for the mail hostname: with a connected Cloudflare token, through
 * a TXT record that Orbit adds itself; else an HTTP check, with a TXT record the admin adds as the fallback. Files from
 * `ORBIT_MAIL_TLS_CERT` / `ORBIT_MAIL_TLS_KEY` win and make this card read only.
 */
function CertificateCard() {
  const certificate = useMailCertificate()
  if (certificate.isPending) return <SettingsCard title="Certificate" description={CERTIFICATE_DESCRIPTION}><Note loading>Loading the certificate…</Note></SettingsCard>
  if (certificate.isError) {
    return (
      <SettingsCard title="Certificate" description={CERTIFICATE_DESCRIPTION}>
        <View className="flex-row flex-wrap items-center gap-2">
          <Note error>{mailProblem(certificate.error, 'The certificate could not be loaded.')}</Note>
          <Button label="Retry" variant="ghost" onPress={() => void certificate.refetch()} />
        </View>
      </SettingsCard>
    )
  }
  return <CertificateBody certificate={certificate.data} />
}

function CertRow({ label, tip, children, first = false }: { label: string; tip?: string; children: ReactNode; first?: boolean }) {
  return (
    <SettingsRow first={first}>
      <View className="flex-1 min-w-0">
        {tip ? <LabelTip label={label} text={tip} className="font-noto-medium text-[13px]" /> : <Text className="font-noto-medium text-[13px]">{label}</Text>}
      </View>
      <View className="shrink items-end">{children}</View>
    </SettingsRow>
  )
}

function CertificateBody({ certificate }: { certificate: MailCertificate }) {
  const { start, verify, cancel } = useCertificateWrites()
  const [notice, setNotice] = useState<Notice>(null)
  const busy = start.isPending || verify.isPending || cancel.isPending
  const { active, pending, hostname, dns_provider: provider } = certificate
  const fromEnvironment = certificate.source === 'environment'
  const failed = (fallback: string) => (error: unknown) => setNotice({ text: mailProblem(error, fallback), error: true })
  const loaded = (next: MailCertificate) => setNotice(next.last_error ? { text: 'No certificate. See the error in the card.', error: true } : { text: 'Certificate loaded' })
  const request = (method: MailCertificateMethod) => {
    setNotice(null)
    start.mutate(method, { onSuccess: (next) => setNotice(requestResult(next)), onError: failed('The certificate could not be requested.') })
  }
  const primary: MailCertificateMethod = provider ? 'dns' : 'http'
  const actions = fromEnvironment || !hostname || pending?.method === 'dns' ? undefined : (
    <>
      {provider ? null : <Button label="Use a DNS record" variant="outline" disabled={busy} onPress={() => request('dns')} />}
      <Button
        label={start.isPending && start.variables === primary ? 'Getting a certificate…' : active ? 'Renew now' : 'Get certificate'}
        loading={start.isPending && start.variables === primary}
        disabled={busy}
        onPress={() => request(primary)}
      />
    </>
  )
  const muted = 'text-[13px] leading-[19px] text-muted-foreground'

  return (
    <SettingsCard title="Certificate" description={CERTIFICATE_DESCRIPTION} actions={actions} flush>
      <>
        {fromEnvironment ? (
          <SettingsRow first>
            <Text className={`flex-1 ${muted}`}>From the files in ORBIT_MAIL_TLS_CERT and ORBIT_MAIL_TLS_KEY. Orbit loads new files within a minute. Remove both settings to let Orbit get the certificate.</Text>
          </SettingsRow>
        ) : !hostname ? (
          <SettingsRow first>
            <Text className={`flex-1 ${muted}`}>Set the mail hostname in the Mail card to get a certificate.</Text>
          </SettingsRow>
        ) : null}
        {active ? (
          <>
            <CertRow label="Names" first={!fromEnvironment && !!hostname}>
              <Text className={`text-right ${muted}`}>{active.names.join(', ')}</Text>
              {active.covers_hostname ? null : <Badge label={`Not ${hostname}`} tone="destructive" />}
            </CertRow>
            <CertRow label="Expires"><Text className={`text-right ${muted}`}>{dateTime(active.not_after)}</Text></CertRow>
            {active.method ? (
              <CertRow label="Checked with" tip="How Let’s Encrypt checked that this server owns the name. Automatic renewal goes through Cloudflare when it is connected, else it uses the HTTP check.">
                <Text className={`text-right ${muted}`}>{METHOD_WORDS[active.method]}{active.issued_at ? `, ${dateTime(active.issued_at)}` : ''}</Text>
              </CertRow>
            ) : null}
            {certificate.renew_after ? <CertRow label="Renews after"><Text className={`text-right ${muted}`}>{dateTime(certificate.renew_after)}</Text></CertRow> : null}
          </>
        ) : !fromEnvironment && hostname ? (
          <SettingsRow first>
            <View className="flex-1 min-w-0">
              <LabelTip
                label="No certificate yet, so the listener offers no STARTTLS."
                text={`The HTTP check needs port 80 of ${hostname} to reach the reverse proxy, which sends /.well-known/acme-challenge/ to Orbit. Behind Coolify or Traefik, the proxy keeps that path for its own certificates, so connect Cloudflare or use a DNS record: you add a TXT record once, and again for each renewal.`}
                className={muted}
              />
            </View>
          </SettingsRow>
        ) : null}
        {!fromEnvironment && hostname ? <DnsProviderRow certificate={certificate} onNotice={setNotice} /> : null}
        {pending?.method === 'dns' && provider && !start.isPending ? (
          <SettingsRow><Text accessibilityRole="text" className={`flex-1 ${muted}`}>Orbit added the TXT record at Cloudflare, and Let’s Encrypt is checking {hostname}.</Text></SettingsRow>
        ) : null}
        {pending?.method === 'dns' && !provider && pending.dns_name && pending.dns_value ? (
          <DnsStep
            name={pending.dns_name}
            value={pending.dns_value}
            busy={busy}
            verifying={verify.isPending}
            onVerify={() => {
              setNotice(null)
              verify.mutate(undefined, { onSuccess: loaded, onError: failed('The record could not be verified.') })
            }}
            onCancel={() => {
              setNotice(null)
              cancel.mutate(undefined, { onError: failed('The request could not be cancelled.') })
            }}
          />
        ) : null}
        {pending?.method === 'http' && !start.isPending ? (
          <SettingsRow><Text accessibilityRole="text" className={`flex-1 ${muted}`}>Let’s Encrypt is checking {hostname} over HTTP.</Text></SettingsRow>
        ) : null}
        {certificate.last_error ? (
          <SettingsRow>
            <View className="flex-1 min-w-0 gap-1">
              <Text accessibilityRole="alert" className="text-[13px] leading-[19px] text-destructive">
                The last request failed{certificate.last_attempt_at ? ` (${dateTime(certificate.last_attempt_at)})` : ''}: {certificate.last_error}
              </Text>
              <Text className={muted}>{provider ? 'Check that the Cloudflare token can edit the DNS records of the zone.' : `Check that port 80 of ${hostname} reaches the reverse proxy, or use a DNS record.`}</Text>
            </View>
          </SettingsRow>
        ) : null}
        {notice ? <SettingsRow><Note error={notice.error}>{notice.text}</Note></SettingsRow> : null}
      </>
    </SettingsCard>
  )
}

/** Cloudflare: connect a token (the dialog) or remove it. */
function DnsProviderRow({ certificate, onNotice }: { certificate: MailCertificate; onNotice: (notice: Notice) => void }) {
  const { removeDnsProvider } = useCertificateWrites()
  const [connecting, setConnecting] = useState(false)
  const [confirm, setConfirm] = useState<ConfirmRequest | null>(null)
  const provider = certificate.dns_provider
  const remove = () =>
    setConfirm({
      title: 'Remove the Cloudflare token?',
      description: 'Orbit then renews the certificate with the HTTP check.',
      confirmLabel: 'Remove',
      danger: true,
      onConfirm: () => {
        onNotice(null)
        removeDnsProvider.mutate(undefined, {
          onSuccess: () => onNotice({ text: 'Cloudflare token removed' }),
          onError: (error) => onNotice({ text: mailProblem(error, 'The token could not be removed.'), error: true }),
        })
      },
    })
  return (
    <CertRow label="DNS provider" tip="With a Cloudflare API token, Orbit adds the TXT record of the DNS check itself, for each renewal too. This works behind any proxy and without port 80.">
      {provider ? (
        <View className="flex-row items-center gap-2">
          <Text className="text-right text-[13px] leading-[19px] text-muted-foreground">Cloudflare · {provider.zone_name ?? provider.zone_id}</Text>
          <Button label="Remove" size="sm" variant="ghost" disabled={removeDnsProvider.isPending} onPress={remove} />
        </View>
      ) : (
        <Button label="Connect Cloudflare" size="sm" variant="outline" onPress={() => setConnecting(true)} />
      )}
      <CloudflareDialog
        visible={connecting}
        onClose={() => setConnecting(false)}
        onConnected={() => {
          setConnecting(false)
          onNotice({ text: 'Cloudflare connected' })
        }}
      />
      <ConfirmDialog request={confirm} onClose={() => setConfirm(null)} />
    </CertRow>
  )
}

function CloudflareDialog({ visible, onClose, onConnected }: { visible: boolean; onClose: () => void; onConnected: () => void }) {
  const { connectCloudflare } = useCertificateWrites()
  const [zoneId, setZoneId] = useState('')
  const [token, setToken] = useState('')
  const ready = zoneId.trim() !== '' && token.trim() !== ''
  const close = () => {
    if (connectCloudflare.isPending) return
    connectCloudflare.reset()
    setZoneId('')
    setToken('')
    onClose()
  }
  const submit = () => {
    if (connectCloudflare.isPending || !ready) return
    connectCloudflare.mutate(
      { zoneId: zoneId.trim(), token: token.trim() },
      {
        onSuccess: () => {
          setZoneId('')
          setToken('')
          onConnected()
        },
      },
    )
  }
  return (
    <Dialog
      visible={visible}
      title="Connect Cloudflare"
      description="Orbit adds the TXT record for Let’s Encrypt itself, gets the certificate and renews it."
      onClose={close}
      footer={
        <>
          <Button label="Cancel" variant="outline" disabled={connectCloudflare.isPending} onPress={close} />
          <Button label={connectCloudflare.isPending ? 'Checking…' : 'Connect'} loading={connectCloudflare.isPending} disabled={connectCloudflare.isPending || !ready} onPress={submit} />
        </>
      }
    >
      <Input
        label="Zone ID"
        help="In Cloudflare, open the zone of the mail hostname. The Overview page shows the Zone ID under API."
        autoCapitalize="none"
        autoCorrect={false}
        placeholder="32 characters, 0–9 and a–f"
        value={zoneId}
        onChangeText={setZoneId}
      />
      <Input
        label="API token"
        help="In Cloudflare, open My Profile → API Tokens and create a token with the permission Zone → DNS → Edit, for this zone only. Orbit checks it, stores it encrypted and never shows it again."
        autoCapitalize="none"
        autoCorrect={false}
        secureTextEntry
        value={token}
        onChangeText={setToken}
      />
      <Button
        label="Open the API tokens page in Cloudflare"
        variant="ghost"
        onPress={() => void WebBrowser.openBrowserAsync('https://dash.cloudflare.com/profile/api-tokens').catch(() => undefined)}
      />
      {connectCloudflare.error ? <Note error>{mailProblem(connectCloudflare.error, 'Cloudflare was not connected.')}</Note> : null}
    </Dialog>
  )
}

function DnsStep({ name, value, busy, verifying, onVerify, onCancel }: { name: string; value: string; busy: boolean; verifying: boolean; onVerify: () => void; onCancel: () => void }) {
  return (
    <View className="gap-3 border-t border-border px-4 py-3">
      <LabelTip
        label="Add this TXT record at your DNS provider, then click Verify."
        text="Orbit looks the record up before it asks Let’s Encrypt, so a record that is not visible yet does not use up the check. DNS can take a few minutes. You can delete the record once the certificate is loaded."
        className="text-[13px] leading-[19px] text-foreground"
      />
      <View className="gap-1">
        <RecordLine label="Name" value={name} copy />
        <RecordLine label="Type" value="TXT" />
        <RecordLine label="Value" value={value} copy />
      </View>
      <View className="flex-row flex-wrap gap-2">
        <Button label={verifying ? 'Verifying…' : 'Verify'} loading={verifying} disabled={busy} onPress={onVerify} />
        <Button label="Cancel" variant="outline" disabled={busy} onPress={onCancel} />
      </View>
    </View>
  )
}

function RecordLine({ label, value, copy = false }: { label: string; value: string; copy?: boolean }) {
  return (
    <View className="min-h-7 flex-row items-center gap-3">
      <Text className="w-12 text-[13px] text-muted-foreground">{label}</Text>
      <Text selectable className="flex-1 font-mono text-[12px]">{value}</Text>
      {copy ? <CopyButton text={value} label={label} /> : <View className="size-7" />}
    </View>
  )
}

const RESULT_TONES: Partial<Record<MailAuthResult, BadgeTone>> = { pass: 'secondary', fail: 'destructive', permerror: 'destructive' }

/**
 * **Test message**: a one-time address `check-…@<verified domain>`, valid for an hour. Mail sent to it from outside
 * proves MX, port 25, TLS and the checks; the card asks for the result every 3 s until it arrives or expires.
 */
function TestCard({ admin, hasProviders }: { admin: MailAdmin; hasProviders: boolean }) {
  const create = useCreateTestAddress()
  const [domainId, setDomainId] = useState(admin.test_domains[0]?.id ?? '')
  const [test, setTest] = useState<MailTestAddress | null>(null)
  const result = useTestAddress(test?.id)
  const options = admin.test_domains.map((domain) => ({ value: domain.id, label: domain.name }))
  const chosen = options.some((option) => option.value === domainId) ? domainId : (options[0]?.value ?? '')
  // mail from a provider reaches the test address too, so the listener is needed only without one
  const unavailable = !admin.enabled && !hasProviders
    ? 'Add an incoming provider in Admin → Mail → Providers, or turn on this server’s SMTP listener (ORBIT_MAIL_ENABLED=true, then restart Orbit).'
    : options.length === 0
      ? 'No workspace has a verified domain yet. Add one in Settings → Mail → Domains of a workspace.'
      : null

  return (
    <SettingsCard
      title="Test message"
      description="Send a mail from an outside account (for example Gmail) to a one-time address. It does not go to a mailbox; the card shows what Orbit saw."
      flush
    >
      <View className="gap-2 px-4 py-3">
        {unavailable ? <Note>{unavailable}</Note> : (
          <>
            <Select label="Domain of the test address" value={chosen} options={options} onChange={setDomainId} />
            <View className="flex-row">
              <Button
                label={create.isPending ? 'Making an address…' : test ? 'New test address' : 'Make a test address'}
                disabled={!chosen || create.isPending}
                onPress={() => create.mutate(chosen, { onSuccess: setTest })}
              />
            </View>
            {create.isError ? <Note error>{mailProblem(create.error, 'The test address could not be made.')}</Note> : null}
          </>
        )}
      </View>
      {test ? <TestResult test={test} result={result.data} failed={result.isError} /> : null}
    </SettingsCard>
  )
}

function TestResult({ test, result, failed }: { test: MailTestAddress; result: MailTestResult | undefined; failed: boolean }) {
  const status = result?.status ?? 'waiting'
  const okText = useTheme().scheme === 'dark' ? 'text-emerald-400' : 'text-emerald-700'
  return (
    <View className="gap-3 border-t border-border px-4 py-3">
      <View className="flex-row flex-wrap items-center gap-2">
        <Text selectable className="font-mono text-[13px]">{test.address}</Text>
        <CopyButton text={test.address} label="Address" />
        <Text className="text-[12px] text-muted-foreground">Valid until {timeOfDay(test.expires_at)}</Text>
      </View>
      {status === 'waiting' ? (
        <View className="flex-row items-center gap-2">
          {failed ? null : <Spinner />}
          <Note>{failed ? 'The result could not be read. Orbit tries again.' : 'Waiting for the message…'}</Note>
        </View>
      ) : null}
      {status === 'expired' ? <Note>The address expired before a message arrived. Make a new one.</Note> : null}
      {status === 'received' && result ? (
        <View className="gap-2">
          <Text className={`font-noto-medium text-[13px] ${okText}`}>The message arrived{result.received_at ? ` at ${dateTime(result.received_at)}` : ''}.</Text>
          <View className="gap-1">
            <ResultLine label="Client address" value={result.peer_ip ?? 'unknown'} mono />
            <ResultLine label="HELO" value={result.helo ?? '—'} mono />
            <ResultLine label="Sender" value={result.mail_from ?? '<>'} mono />
            <ResultLine label="TLS" value={result.tls ? `${result.tls.version} (${result.tls.cipher})` : 'None: the message came without TLS'} />
          </View>
          {result.auth ? (
            <View className="flex-row flex-wrap items-center gap-1.5">
              <Badge label={`SPF: ${result.auth.spf}`} tone={RESULT_TONES[result.auth.spf] ?? 'outline'} />
              <Badge label={`DKIM: ${result.auth.dkim}`} tone={RESULT_TONES[result.auth.dkim] ?? 'outline'} />
              <Badge label={`DMARC: ${result.auth.dmarc}`} tone={RESULT_TONES[result.auth.dmarc] ?? 'outline'} />
              {result.auth.aligned_domain ? <Text className="text-[12px] text-muted-foreground">Aligned with {result.auth.aligned_domain}</Text> : null}
            </View>
          ) : <Text className="text-[12px] text-muted-foreground">No authentication results were recorded.</Text>}
        </View>
      ) : null}
    </View>
  )
}

function ResultLine({ label, value, mono = false }: { label: string; value: string; mono?: boolean }) {
  return (
    <View className="flex-row gap-4">
      <Text className="w-28 text-[12px] text-muted-foreground">{label}</Text>
      <Text selectable className={`flex-1 text-[12px] ${mono ? 'font-mono' : ''}`}>{value}</Text>
    </View>
  )
}
