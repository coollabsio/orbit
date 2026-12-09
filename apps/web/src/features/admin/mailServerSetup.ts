import type { MailAdmin } from '@orbit/api/generated/types.gen'
import type { SetupStep } from '@/features/settings/pages/mail/domainSetup'

// The setup of this server's own MX as steps in task order, from the Mail switch to a test message from outside.

export type ServerStepKey = 'mail' | 'listener' | 'hostname' | 'address' | 'certificate' | 'domain' | 'test' | 'ptr'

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

export const firstOpenServerStep = (steps: ServerStep[]): ServerStepKey | null =>
  steps.find((item) => item.state !== 'done' && item.state !== 'blocked' && !item.optional)?.key ?? null
