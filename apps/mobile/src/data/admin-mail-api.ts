/**
 * The web's Admin → Mail and Admin → Limits → Email calls (root user only) and their pure rules: the steps to receive
 * mail on this server and the send limit forms. No React.
 */
import {
  cancelMailCertificateOrder,
  clearMailDnsProvider,
  setMailDnsProvider,
  setMailHostname,
  createMailTestAddress,
  getMailAdmin,
  getMailCertificate,
  getMailSendTiers,
  getMailTestAddress,
  listMailSendPolicies,
  resumeMailSending,
  setMailAdmin,
  setMailSendPolicy,
  setMailSendTiers,
  startMailCertificate,
  verifyMailCertificate,
} from '@orbit/api/generated/sdk.gen'
import type {
  Limits,
  MailAdmin,
  MailCertificate,
  MailCertificateMethod,
  MailSendPolicy,
  MailTestAddress,
  MailTestResult,
  SetMailAdminBody,
  SetMailSendPolicyBody,
  TierLimits,
} from '@orbit/api/generated/types.gen'

import type { SetupStep } from './mail-domain-setup'
import type { OrbitClient } from './orbit'

export type { Limits, MailAdmin, MailCertificate, MailCertificateMethod, MailSendPolicy, MailTestAddress, MailTestResult, TierLimits }

/** The web's `queryKeys.adminMail*`. */
export const adminMailKeys = {
  admin: ['admin', 'mail'] as const,
  certificate: ['admin', 'mail', 'certificate'] as const,
  sendPolicies: ['admin', 'mail', 'send-policies'] as const,
  sendTiers: ['admin', 'mail', 'send-tiers'] as const,
  test: (testId: string) => ['admin', 'mail', 'test', testId] as const,
}

/** The certificate and a test address are asked for again every 3 s while they wait. */
export const POLL_MS = 3000

export async function mailAdmin(client: OrbitClient): Promise<MailAdmin> {
  return (await getMailAdmin({ client, throwOnError: true })).data
}

/** An absent field stays. */
export async function saveMailAdmin(client: OrbitClient, body: SetMailAdminBody): Promise<MailAdmin> {
  return (await setMailAdmin({ client, body, throwOnError: true })).data
}

export async function mailCertificate(client: OrbitClient): Promise<MailCertificate> {
  return (await getMailCertificate({ client, throwOnError: true })).data
}

/** `http` validates and issues in the request (up to about a minute); `dns` answers with the TXT record to add. */
export async function startCertificate(client: OrbitClient, method: MailCertificateMethod): Promise<MailCertificate> {
  return (await startMailCertificate({ client, body: { method }, throwOnError: true })).data
}

export async function verifyCertificate(client: OrbitClient): Promise<MailCertificate> {
  return (await verifyMailCertificate({ client, throwOnError: true })).data
}

export async function cancelCertificate(client: OrbitClient): Promise<MailCertificate> {
  return (await cancelMailCertificateOrder({ client, throwOnError: true })).data
}

/** The server checks the token on the zone before it stores it. */
export async function connectCloudflare(client: OrbitClient, zoneId: string, token: string): Promise<MailCertificate> {
  return (await setMailDnsProvider({ client, body: { provider: 'cloudflare', zone_id: zoneId, api_token: token }, throwOnError: true })).data
}

/** `null` removes the name. Refused when ORBIT_MAIL_HOSTNAME sets it. */
export async function saveHostname(client: OrbitClient, hostname: string | null): Promise<MailCertificate> {
  return (await setMailHostname({ client, body: { hostname }, throwOnError: true })).data
}

export async function removeDnsProvider(client: OrbitClient): Promise<MailCertificate> {
  return (await clearMailDnsProvider({ client, throwOnError: true })).data
}

/** A one-time address `check-…@<domain>`, valid for an hour. */
export async function createTestAddress(client: OrbitClient, domainId: string): Promise<MailTestAddress> {
  return (await createMailTestAddress({ client, body: { domain_id: domainId }, throwOnError: true })).data
}

export async function testAddress(client: OrbitClient, testId: string): Promise<MailTestResult> {
  return (await getMailTestAddress({ client, path: { test_id: testId }, throwOnError: true })).data
}

export async function sendTiers(client: OrbitClient): Promise<TierLimits> {
  return (await getMailSendTiers({ client, throwOnError: true })).data
}

export async function saveSendTiers(client: OrbitClient, body: TierLimits): Promise<TierLimits> {
  return (await setMailSendTiers({ client, body, throwOnError: true })).data
}

/** Every workspace's tier, use, rates and pause, paused ones first. */
export async function sendPolicies(client: OrbitClient): Promise<MailSendPolicy[]> {
  return (await listMailSendPolicies({ client, throwOnError: true })).data.items
}

export async function saveSendPolicy(client: OrbitClient, workspaceId: string, body: SetMailSendPolicyBody): Promise<MailSendPolicy> {
  return (await setMailSendPolicy({ client, path: { workspace_id: workspaceId }, body, throwOnError: true })).data
}

export async function resumeSending(client: OrbitClient, workspaceId: string): Promise<MailSendPolicy> {
  return (await resumeMailSending({ client, path: { workspace_id: workspaceId }, throwOnError: true })).data
}

// Receive mail on this server: the web's `mailServerSetup.ts`

export type ServerStepKey = 'mail' | 'listener' | 'hostname' | 'address' | 'certificate' | 'domain' | 'test' | 'ptr'

/** The setup of this server's own MX as steps in task order, from the Mail switch to a test message from outside. */
export interface ServerStep extends Omit<SetupStep, 'key'> {
  key: ServerStepKey
  /** What to do when the step is not done. */
  fix?: string
}

const NEEDS_HOSTNAME = 'Set the mail hostname first'

function step(key: ServerStepKey, title: string, help: string, state: SetupStep['state'], summary: string, fix?: string, optional = false): ServerStep {
  return { key, title, help, state, summary, fix: state === 'done' ? undefined : fix, optional, records: [] }
}

export function serverSteps(admin: MailAdmin, hasProviders: boolean): ServerStep[] {
  const { hostname, listener } = admin
  const cert = listener.cert
  const steps: ServerStep[] = [
    step('mail', 'Turn on Mail', 'Every workspace gets the Mail app and its settings.', admin.mail_enabled ? 'done' : 'todo', admin.mail_enabled ? 'On' : 'Off'),
    !admin.enabled
      ? step('listener', 'Start the SMTP listener', 'Orbit receives mail on port 25 itself. Without it, domains need an incoming provider.', 'todo', 'Off',
          hasProviders
            ? 'Domains receive through providers now. To receive on this server too, set ORBIT_MAIL_ENABLED=true and restart Orbit.'
            : 'Set ORBIT_MAIL_ENABLED=true and restart Orbit, then open port 25 to this server. Or add an incoming provider in Admin → Mail → Providers (no port 25 needed).')
      : listener.running
        ? step('listener', 'Start the SMTP listener', 'Orbit receives mail on port 25 itself.', 'done', `Running on ${listener.address ?? 'its port'}`)
        : step('listener', 'Start the SMTP listener', 'Orbit receives mail on port 25 itself.', 'problem', 'Not running',
            'Read the server log. The address may be in use: check ORBIT_MAIL_SMTP_BIND and ORBIT_MAIL_SMTP_PORT.'),
    step('hostname', 'Set the mail hostname', 'The SMTP greeting, the MX target of every domain and the name the certificate must cover.',
      hostname ? 'done' : 'todo', hostname ?? 'None', 'Enter a name such as mx.example.com.'),
    addressStep(admin),
  ]

  const certHelp = 'Senders use STARTTLS when the certificate covers the mail hostname.'
  const relay = admin.mode === 'relay'
  if (!hostname) steps.push({ ...step('certificate', 'Get a certificate', certHelp, 'blocked', NEEDS_HOSTNAME), optional: relay })
  else if (!cert) {
    steps.push(step('certificate', 'Get a certificate', certHelp, 'todo', 'None',
      relay
        ? 'Optional in relay mode, when the relay is on a private network.'
        : 'Behind Coolify or Traefik, connect Cloudflare in the Certificate card first: the HTTP check cannot reach Orbit there. Or set ORBIT_MAIL_TLS_CERT and ORBIT_MAIL_TLS_KEY.',
      relay))
  } else if (!cert.covers_hostname) {
    steps.push(step('certificate', 'Get a certificate', certHelp, 'problem', `Names ${cert.names.join(', ')}`, `Get a certificate for ${hostname}.`, relay))
  } else if (cert.expires_soon) {
    steps.push(step('certificate', 'Get a certificate', certHelp, 'todo', 'Expires soon', 'Renew it. Orbit loads the new certificate within a minute, without a restart.', relay))
  } else {
    steps.push(step('certificate', 'Get a certificate', certHelp, 'done', `Covers ${hostname}`, undefined, relay))
  }

  const domains = admin.test_domains.length
  steps.push(step('domain', 'Add a domain in a workspace', 'Each workspace adds its domains and publishes their records, the MX record included.',
    domains > 0 ? 'done' : 'todo', domains > 0 ? `${domains} verified` : 'None verified',
    'Open Settings → Mail → Domains of a workspace, add the domain and publish its records.'))
  steps.push(testStep(admin))
  // only directly sent mail leaves from this server's address, so only then do receivers check its PTR
  if (admin.direct_sending) steps.push(ptrStep(admin))
  return steps
}

function addressStep(admin: MailAdmin): ServerStep {
  const title = 'Point the hostname to this server'
  const help = 'An A record (and AAAA for IPv6) of the mail hostname with this server\'s public address.'
  const addresses = admin.ptr.addresses.map((address) => address.ip).join(', ')
  if (!admin.hostname) return step('address', title, help, 'blocked', NEEDS_HOSTNAME)
  switch (admin.ptr.status) {
    case 'no_hostname':
      return step('address', title, help, 'blocked', NEEDS_HOSTNAME)
    case 'no_address':
      return step('address', title, help, 'todo', 'No A record', `Add an A (and AAAA) record for ${admin.hostname} with this server's public address.`)
    case 'unknown':
      return step('address', title, help, 'unknown', 'The DNS did not answer', 'Check again. Check ORBIT_MAIL_DNS_RESOLVER if it keeps failing.')
    default:
      return step('address', title, help, 'done', addresses)
  }
}

function testStep(admin: MailAdmin): ServerStep {
  const title = 'Send a test message'
  const help = 'Mail from an outside account proves the MX record, port 25, TLS and the client address.'
  const { listener } = admin
  if (!admin.enabled) return step('test', title, help, 'todo', 'Not yet', 'Use the Test message card below.')
  if (listener.bridge_peers > 0) {
    return step('test', title, help, 'problem', 'Client address lost',
      `${listener.bridge_peers} ${listener.bridge_peers === 1 ? 'connection' : 'connections'} came from a Docker bridge address. Tests sent from this server always show this: ignore them. For real senders, turn on IPv6 on Orbit's Docker network. Behind a load balancer, use PROXY protocol v2 and ORBIT_MAIL_PROXY_CIDRS.`)
  }
  if (listener.loopback_peers > 0) {
    return step('test', title, help, 'problem', 'Client address lost',
      `${listener.loopback_peers} ${listener.loopback_peers === 1 ? 'connection' : 'connections'} came from 127.0.0.1 or ::1 without a PROXY header. A proxy on this host hides the sender, so SPF checks the wrong address. Make the proxy send PROXY protocol v2 and set ORBIT_MAIL_PROXY_CIDRS=127.0.0.1/32,::1/128, or publish port 25 to Orbit directly.`)
  }
  if (listener.last_peer_ip) return step('test', title, help, 'done', `Last client ${listener.last_peer_ip}`)
  return step('test', title, help, 'todo', 'No mail yet', 'Use the Test message card below.')
}

function ptrStep(admin: MailAdmin): ServerStep {
  const title = 'Set the reverse DNS'
  const help = 'Receivers of mail sent directly from this server expect the PTR of each address to name the mail hostname. Receiving does not need it.'
  const addresses = admin.ptr.addresses.map((address) => `${address.ip} → ${address.names.join(', ') || 'no PTR'}`).join('; ')
  switch (admin.ptr.status) {
    case 'ok':
      return step('ptr', title, help, 'done', 'Matches', undefined, true)
    case 'mismatch':
      return step('ptr', title, help, 'todo', addresses, `Ask your hosting provider to set the PTR record of each address to ${admin.hostname}.`, true)
    case 'unknown':
      return step('ptr', title, help, 'unknown', 'The DNS did not answer', 'Check again.', true)
    default:
      return step('ptr', title, help, 'blocked', 'Point the hostname to this server first', undefined, true)
  }
}

/** The first needed step that is open: it opens first. `null` when only blocked or recommended steps are left. */
export const firstOpenServerStep = (steps: ServerStep[]): ServerStepKey | null =>
  steps.find((item) => item.state !== 'done' && item.state !== 'blocked' && !item.optional)?.key ?? null

// Send limits

export const LIMIT_FIELDS: { name: keyof Limits; label: string }[] = [
  { name: 'per_user_hour', label: 'Each member, an hour' },
  { name: 'per_user_day', label: 'Each member, a day' },
  { name: 'per_ws_hour', label: 'Workspace, an hour' },
  { name: 'per_ws_day', label: 'Workspace, a day' },
  { name: 'max_recipients', label: 'Recipients of one message' },
]

const MAX_LIMIT = 10_000_000

export type LimitTexts = Record<keyof Limits, string>

/** The numbers a custom policy starts from when the workspace has no limits (the Standard defaults). */
export const STANDARD_LIMITS: Limits = { per_user_hour: 500, per_user_day: 2_000, per_ws_hour: 2_000, per_ws_day: 10_000, max_recipients: 100 }

export const limitTexts = (limits: Limits): LimitTexts => ({
  per_user_hour: String(limits.per_user_hour),
  per_user_day: String(limits.per_user_day),
  per_ws_hour: String(limits.per_ws_hour),
  per_ws_day: String(limits.per_ws_day),
  max_recipients: String(limits.max_recipients),
})

export const limitNumbers = (texts: LimitTexts) => Object.fromEntries(LIMIT_FIELDS.map((field) => [field.name, Number(texts[field.name])])) as unknown as Limits

/** Each number a whole number from 1 to 10,000,000, as the server asks. */
export const limitsValid = (limits: Limits) => LIMIT_FIELDS.every((field) => Number.isInteger(limits[field.name]) && limits[field.name] >= 1 && limits[field.name] <= MAX_LIMIT)
