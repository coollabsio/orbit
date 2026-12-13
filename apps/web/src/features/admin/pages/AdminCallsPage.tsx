import { useState } from 'react'
import { toast } from 'sonner'
import type { CallRoute, CallSettingsView, TurnMode } from '@orbit/api/generated/types.gen'
import { ApiProblem } from '@orbit/api/problem'
import { InfoTip } from '@/components/common/InfoTip'
import { SettingsCard } from '@/components/common/SettingsCard'
import { Button } from '@/components/ui/button'
import { Input } from '@/components/ui/input'
import { Select, SelectContent, SelectItem, SelectTrigger, SelectValue } from '@/components/ui/select'
import { LoadingText } from '@/components/ui/spinner'
import { Switch } from '@/components/ui/switch'
import { fetchIceTestServers, useCallSettings, useSaveCallSettings } from '@/features/admin/api'
import { SetByEnvironment } from '@/features/admin/components/SetByEnvironment'
import { callSettingsChanges, callSettingsForm, type CallSettingsForm } from '@/features/admin/lib/callSettings'
import { SettingsRow } from '@/features/settings/components/SettingsParts'
import { testTurn, type TurnTestResult } from '@/features/calls/turnTest'

const VARIABLE: Record<string, string> = {
  enabled: 'ORBIT_CALLS_ENABLED',
  p2p_limit: 'ORBIT_CALLS_P2P_LIMIT',
  route: 'ORBIT_CALLS_ROUTE',
  max_people: 'ORBIT_CALLS_MAX_PEOPLE',
  turn_mode: 'ORBIT_CALLS_TURN',
  turn_urls: 'ORBIT_CALLS_TURN_URLS',
  turn_secret: 'ORBIT_CALLS_TURN_SECRET',
}
const LIMITS = [2, 3, 4, 5, 6].map((value) => ({ value: String(value), label: `${value} people` }))
const MAX_PEOPLE = [6, 10, 25, 50, 100].map((value) => ({ value: String(value), label: `${value} people` }))
const ROUTES: { value: CallRoute; label: string }[] = [
  { value: 'p2p', label: 'Peer-to-peer' },
  { value: 'relay', label: 'Relay' },
]
const TURN_MODES: { value: TurnMode; label: string }[] = [
  { value: 'builtin', label: 'Built-in' },
  { value: 'external', label: 'External' },
  { value: 'off', label: 'Off' },
]
const CAMERA_KBPS = [1000, 1500, 2500, 4000, 6000].map((value) => ({ value: String(value), label: `${value / 1000} Mb/s` }))
const SCREEN_HEIGHTS = [720, 1080, 1440, 2160].map((value) => ({ value: String(value), label: `${value}p` }))
const SCREEN_FPS = [15, 30, 60].map((value) => ({ value: String(value), label: `${value} fps` }))
const TEST_TEXT: Record<TurnTestResult, string> = {
  ok: 'TURN works: this browser got a relay address.',
  unreachable: 'TURN is not reachable from this browser. Check the address, the firewall and the ports below.',
  none: 'There is no TURN server to test.',
}

/** Whole minutes since `startedAt`, at least 1. The list reloads every 15 seconds. */
function minutesSince(startedAt: number) {
  return Math.max(1, Math.round((Date.now() - startedAt) / 60_000))
}

function problemText(error: unknown, fallback: string) {
  return error instanceof ApiProblem ? error.detail : fallback
}

/** Voice and video calls: on or off, how media goes between devices, TURN, video limits and the open calls. */
export function AdminCallsPage() {
  const settings = useCallSettings()
  if (settings.isPending) return <SettingsCard title="Calls"><p><LoadingText>Loading settings…</LoadingText></p></SettingsCard>
  if (settings.isError) return <SettingsCard title="Calls"><p role="alert">Settings could not be loaded. <Button variant="ghost" onClick={() => void settings.refetch()}>Retry</Button></p></SettingsCard>
  return <CallSettings key={JSON.stringify(settings.data)} view={settings.data} />
}

function CallSettings({ view }: { view: CallSettingsView }) {
  const save = useSaveCallSettings()
  const saved = callSettingsForm(view)
  const [turn, setTurn] = useState({ urls: saved.turn_urls, secret: '' })
  const [test, setTest] = useState<TurnTestResult | 'testing' | null>(null)
  const locked = (field: string) => view.locked.includes(field)
  function change(partial: Partial<CallSettingsForm>, message: string) {
    const body = callSettingsChanges(saved, { ...saved, ...partial }, view.locked)
    if (Object.keys(body).length === 0) return
    save.mutate(body, {
      onSuccess: () => toast(message),
      onError: (error) => toast.error(problemText(error, 'Call settings could not be saved.')),
    })
  }
  async function runTest() {
    setTest('testing')
    try {
      setTest(await testTurn(await fetchIceTestServers()))
    } catch {
      setTest('unreachable')
    }
  }
  const lockNote = (field: string) => (locked(field) ? <SetByEnvironment variable={VARIABLE[field]!} /> : null)

  return (
    <>
      <SettingsCard title="Calls" description="Voice and video calls with screen sharing in DMs, group DMs and channels. DMs ring; channels have drop-in calls." flush>
        <div className="flex flex-col divide-y">
          <SettingsRow className="flex-nowrap">
            <div className="flex min-w-0 flex-1 flex-col gap-0.5 text-[0.8125rem]">
              <span className="font-medium text-foreground">Calls</span>
              {lockNote('enabled')}
            </div>
            <Switch aria-label="Calls" checked={view.enabled} disabled={locked('enabled') || save.isPending} onCheckedChange={(checked: boolean) => change({ enabled: checked }, checked ? 'Calls are on. Restart Orbit to start TURN and the SFU.' : 'Calls are off')} />
          </SettingsRow>
          <SettingsRow className="flex-nowrap">
            <div className="flex min-w-0 flex-1 flex-col gap-0.5 text-[0.8125rem]">
              <span className="inline-flex items-center gap-1.5 font-medium text-foreground">
                Media route
                <InfoTip text="Peer-to-peer: each device sends its audio and video to the others directly (through TURN when a direct path fails), and sees their IP addresses; a call larger than the peer-to-peer limit moves to Orbit's SFU. Relay: every call goes through Orbit's SFU, which hides IP addresses and needs one UDP port open." />
              </span>
              {lockNote('route')}
              {view.enabled && !view.sfu_running ? (
                <span role="alert" className="text-xs text-amber-600 dark:text-amber-400">
                  The SFU does not run on this server, so every call stays peer to peer. It needs a public address and UDP port {view.sfu_port}; see the server log.
                </span>
              ) : null}
            </div>
            <Select items={ROUTES} value={view.route} disabled={locked('route') || save.isPending} onValueChange={(value) => change({ route: value as CallRoute }, value === 'relay' ? 'Calls go through the SFU' : 'Calls go peer to peer')}>
              <SelectTrigger aria-label="Media route" className="w-40"><SelectValue /></SelectTrigger>
              <SelectContent>
                {ROUTES.map((option) => <SelectItem key={option.value} value={option.value}>{option.label}</SelectItem>)}
              </SelectContent>
            </Select>
          </SettingsRow>
          <SettingsRow className="flex-nowrap">
            <div className="flex min-w-0 flex-1 flex-col gap-0.5 text-[0.8125rem]">
              <span className="inline-flex items-center gap-1.5 font-medium text-foreground">
                Most people in a call
                <InfoTip text="The largest call, through Orbit's SFU. Each device sends its video once; the SFU sends each person the quality their connection carries." />
              </span>
              {lockNote('max_people')}
            </div>
            <Select items={MAX_PEOPLE.some((option) => option.value === String(view.max_people)) ? MAX_PEOPLE : [...MAX_PEOPLE, { value: String(view.max_people), label: `${view.max_people} people` }]} value={String(view.max_people)} disabled={locked('max_people') || save.isPending} onValueChange={(value) => change({ max_people: Number(value) }, 'Call size saved')}>
              <SelectTrigger aria-label="Most people in a call" className="w-40"><SelectValue /></SelectTrigger>
              <SelectContent>
                {MAX_PEOPLE.map((option) => <SelectItem key={option.value} value={option.value}>{option.label}</SelectItem>)}
              </SelectContent>
            </Select>
          </SettingsRow>
          <SettingsRow className="flex-nowrap">
            <div className="flex min-w-0 flex-1 flex-col gap-0.5 text-[0.8125rem]">
              <span className="inline-flex items-center gap-1.5 font-medium text-foreground">
                Peer-to-peer limit
                <InfoTip text="In a peer-to-peer call each device sends its video once to every other device, so its upload grows with each person. A call larger than this moves to Orbit's SFU." />
              </span>
              {lockNote('p2p_limit')}
            </div>
            <Select items={LIMITS} value={String(view.p2p_limit)} disabled={locked('p2p_limit') || save.isPending} onValueChange={(value) => change({ p2p_limit: Number(value) }, 'Call size saved')}>
              <SelectTrigger aria-label="Peer-to-peer limit" className="w-40"><SelectValue /></SelectTrigger>
              <SelectContent>
                {LIMITS.map((option) => <SelectItem key={option.value} value={option.value}>{option.label}</SelectItem>)}
              </SelectContent>
            </Select>
          </SettingsRow>
        </div>
      </SettingsCard>

      <SettingsCard title="TURN server" description="TURN relays the media of two devices that cannot reach each other directly, for example behind a strict firewall." flush>
        <div className="flex flex-col divide-y">
          <SettingsRow className="flex-nowrap">
            <div className="flex min-w-0 flex-1 flex-col gap-0.5 text-[0.8125rem]">
              <span className="inline-flex items-center gap-1.5 font-medium text-foreground">
                TURN
                <InfoTip text="Built-in: Orbit's own TURN server (UDP). External: your TURN server, for example coturn on port 443 for networks that block UDP. Off: calls only work where devices reach each other, such as one office network." />
              </span>
              {lockNote('turn_mode')}
            </div>
            <Select items={TURN_MODES} value={view.turn_mode} disabled={locked('turn_mode') || save.isPending} onValueChange={(value) => change({ turn_mode: value as TurnMode, turn_urls: turn.urls, turn_secret: turn.secret }, 'TURN saved. Restart Orbit to apply it.')}>
              <SelectTrigger aria-label="TURN" className="w-40"><SelectValue /></SelectTrigger>
              <SelectContent>
                {TURN_MODES.map((option) => <SelectItem key={option.value} value={option.value}>{option.label}</SelectItem>)}
              </SelectContent>
            </Select>
          </SettingsRow>

          {view.turn_mode === 'builtin' ? (
            <SettingsRow className="flex-nowrap">
              <div className="flex min-w-0 flex-1 flex-col gap-1 text-[0.8125rem]">
                <span className="inline-flex items-center gap-1.5 font-medium text-foreground">
                  Address and ports
                  <InfoTip text="Open these UDP ports to the internet. Set ORBIT_CALLS_PUBLIC_IP when Orbit runs behind NAT or in Docker. Orbit reads the TURN settings at startup." />
                </span>
                <span className="font-mono text-xs text-muted-foreground">
                  {view.public_ip ?? 'no address'} · UDP {view.turn_port} · relays UDP {view.relay_ports} · SFU UDP {view.sfu_port}
                </span>
                {!view.public_ip_set && (view.public_ip_private || !view.public_ip) ? (
                  <span role="alert" className="text-xs text-amber-600 dark:text-amber-400">
                    This is a private address: devices outside this network cannot reach TURN. Set ORBIT_CALLS_PUBLIC_IP.
                  </span>
                ) : null}
              </div>
            </SettingsRow>
          ) : null}

          {view.turn_mode === 'external' || locked('turn_urls') ? (
            <SettingsRow>
              <form
                className="flex w-full flex-col gap-2"
                onSubmit={(event) => {
                  event.preventDefault()
                  change({ turn_urls: turn.urls, turn_secret: turn.secret }, 'External TURN saved')
                  setTurn((current) => ({ ...current, secret: '' }))
                }}
              >
                <label className="flex flex-col gap-1 text-[0.8125rem] font-medium">
                  URLs
                  <Input value={turn.urls} disabled={locked('turn_urls')} placeholder="turn:turn.example.com:3478, turns:turn.example.com:443" onChange={(event) => setTurn({ ...turn, urls: event.target.value })} />
                </label>
                {lockNote('turn_urls')}
                <label className="flex flex-col gap-1 text-[0.8125rem] font-medium">
                  <span className="inline-flex items-center gap-1.5">
                    Shared secret
                    <InfoTip text="coturn's static-auth-secret (with use-auth-secret). Orbit gives each device a password that expires after a day." />
                  </span>
                  <Input type="password" autoComplete="off" value={turn.secret} disabled={locked('turn_secret')} placeholder={view.turn_secret_set ? 'Saved (leave empty to keep it)' : ''} onChange={(event) => setTurn({ ...turn, secret: event.target.value })} />
                </label>
                {lockNote('turn_secret')}
                <div>
                  <Button type="submit" size="sm" disabled={save.isPending || (locked('turn_urls') && locked('turn_secret'))}>Save</Button>
                </div>
              </form>
            </SettingsRow>
          ) : null}

          {view.turn_mode !== 'off' ? (
            <SettingsRow className="flex-nowrap">
              <div className="flex min-w-0 flex-1 flex-col gap-0.5 text-[0.8125rem]">
                <span className="font-medium text-foreground">Test from this browser</span>
                {test && test !== 'testing' ? (
                  <span role="status" className={test === 'ok' ? 'text-xs text-emerald-600 dark:text-emerald-400' : 'text-xs text-destructive'}>{TEST_TEXT[test]}</span>
                ) : null}
              </div>
              <Button type="button" variant="outline" size="sm" disabled={test === 'testing'} onClick={() => void runTest()}>
                {test === 'testing' ? 'Testing…' : 'Test TURN'}
              </Button>
            </SettingsRow>
          ) : null}
        </div>
      </SettingsCard>

      <SettingsCard title="Video" description="The most each device sends. On a slow connection, Orbit lowers the quality by itself." flush>
        <div className="flex flex-col divide-y">
          <LimitRow label="Camera bitrate" options={CAMERA_KBPS} value={view.camera_max_kbps} disabled={save.isPending} onChange={(value) => change({ camera_max_kbps: value }, 'Camera bitrate saved')} />
          <LimitRow label="Screen share resolution" options={SCREEN_HEIGHTS} value={view.screen_max_height} disabled={save.isPending} onChange={(value) => change({ screen_max_height: value }, 'Screen share resolution saved')} />
          <LimitRow label="Screen share frame rate" options={SCREEN_FPS} value={view.screen_max_fps} disabled={save.isPending} onChange={(value) => change({ screen_max_fps: value }, 'Screen share frame rate saved')} />
        </div>
      </SettingsCard>

      <SettingsCard title="Calls now" flush>
        {view.active.length === 0 ? (
          <p className="px-4 py-3 text-sm text-muted-foreground">No calls right now.</p>
        ) : (
          <ul className="flex flex-col divide-y">
            {view.active.map((call) => (
              <li key={call.call_id} className="flex items-center gap-2 px-4 py-2.5 text-sm">
                <span className="font-medium">{call.conversation_kind === 'dm' ? 'Direct message' : `#${call.conversation_name}`}</span>
                <span className="text-muted-foreground">· {call.workspace_name}</span>
                <span className="ml-auto text-xs text-muted-foreground">
                  {call.participants} {call.participants === 1 ? 'person' : 'people'} · {call.route === 'p2p' ? 'P2P' : 'Relay'} · {minutesSince(call.started_at)} min
                </span>
              </li>
            ))}
          </ul>
        )}
      </SettingsCard>
    </>
  )
}

function LimitRow({ label, options, value, disabled, onChange }: { label: string; options: { value: string; label: string }[]; value: number; disabled: boolean; onChange: (value: number) => void }) {
  const items = options.some((option) => option.value === String(value)) ? options : [...options, { value: String(value), label: String(value) }]
  return (
    <SettingsRow className="flex-nowrap">
      <span className="min-w-0 flex-1 text-[0.8125rem] font-medium text-foreground">{label}</span>
      <Select items={items} value={String(value)} disabled={disabled} onValueChange={(next) => onChange(Number(next))}>
        <SelectTrigger aria-label={label} className="w-40"><SelectValue /></SelectTrigger>
        <SelectContent>
          {items.map((option) => <SelectItem key={option.value} value={option.value}>{option.label}</SelectItem>)}
        </SelectContent>
      </Select>
    </SettingsRow>
  )
}
