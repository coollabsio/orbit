import { useEffect, useState } from 'react'
import { InfoTip } from '@/components/common/InfoTip'
import { SettingsCard } from '@/components/common/SettingsCard'
import { Button } from '@/components/ui/button'
import { Select, SelectContent, SelectItem, SelectTrigger, SelectValue } from '@/components/ui/select'
import { SettingsRow } from '@/features/settings/components/SettingsParts'
import type { NoiseMode } from '@orbit/calls/types'
import { MediaVideo } from '../components/MediaVideo'
import { useCallPrefs, writeCallPrefs } from '../prefs'

const NOISE: { value: NoiseMode; label: string }[] = [
  { value: 'enhanced', label: 'Enhanced' },
  { value: 'standard', label: 'Standard' },
  { value: 'off', label: 'Off' },
]
const DEFAULT = '__default'

/** Account settings → Voice & video: the devices and the noise filter of calls on this device. */
export function VoiceVideoPage() {
  const prefs = useCallPrefs()
  const [devices, setDevices] = useState<MediaDeviceInfo[]>([])
  const [preview, setPreview] = useState<MediaStream | null>(null)
  useEffect(() => {
    const read = () => void navigator.mediaDevices?.enumerateDevices().then(setDevices).catch(() => {})
    read()
    navigator.mediaDevices?.addEventListener('devicechange', read)
    return () => navigator.mediaDevices?.removeEventListener('devicechange', read)
  }, [])
  useEffect(() => () => preview?.getTracks().forEach((track) => track.stop()), [preview])
  async function testCamera() {
    if (preview) {
      setPreview(null)
      return
    }
    try {
      const stream = await navigator.mediaDevices.getUserMedia({ video: prefs.camera ? { deviceId: { ideal: prefs.camera } } : true })
      setPreview(stream)
      // Labels show once the browser has the permission.
      setDevices(await navigator.mediaDevices.enumerateDevices())
    } catch {
      setPreview(null)
    }
  }
  const list = (kind: MediaDeviceKind) => [
    { value: DEFAULT, label: 'System default' },
    ...devices.filter((device) => device.kind === kind && device.deviceId && device.deviceId !== 'default').map((device, index) => ({ value: device.deviceId, label: device.label || `Device ${index + 1}` })),
  ]
  const deviceRow = (label: string, kind: MediaDeviceKind, key: 'mic' | 'camera' | 'speaker') => {
    const items = list(kind)
    return (
      <SettingsRow className="flex-nowrap">
        <span className="min-w-0 flex-1 text-[0.8125rem] font-medium text-foreground">{label}</span>
        <Select items={items} value={prefs[key] ?? DEFAULT} onValueChange={(value) => writeCallPrefs({ [key]: value === DEFAULT ? undefined : value })}>
          <SelectTrigger aria-label={label} className="w-56"><SelectValue /></SelectTrigger>
          <SelectContent>
            {items.map((item) => <SelectItem key={item.value} value={item.value}>{item.label}</SelectItem>)}
          </SelectContent>
        </Select>
      </SettingsRow>
    )
  }
  return (
    <>
      <SettingsCard title="Voice" description="The microphone and speakers of calls on this device." flush>
        <div className="flex flex-col divide-y">
          {deviceRow('Microphone', 'audioinput', 'mic')}
          {deviceRow('Speaker', 'audiooutput', 'speaker')}
          <SettingsRow className="flex-nowrap">
            <span className="inline-flex min-w-0 flex-1 items-center gap-1.5 text-[0.8125rem] font-medium text-foreground">
              Noise suppression
              <InfoTip text="Enhanced: RNNoise, an open-source neural filter that removes keyboards, fans and street noise. Standard: the browser's own filter, lighter on the CPU. Off: your microphone as it is, for music. Applies to your next call." />
            </span>
            <Select items={NOISE} value={prefs.noise} onValueChange={(value) => writeCallPrefs({ noise: value as NoiseMode })}>
              <SelectTrigger aria-label="Noise suppression" className="w-56"><SelectValue /></SelectTrigger>
              <SelectContent>
                {NOISE.map((item) => <SelectItem key={item.value} value={item.value}>{item.label}</SelectItem>)}
              </SelectContent>
            </Select>
          </SettingsRow>
        </div>
      </SettingsCard>
      <SettingsCard title="Video" flush>
        <div className="flex flex-col divide-y">
          {deviceRow('Camera', 'videoinput', 'camera')}
          <SettingsRow>
            <div className="flex w-full flex-col gap-3">
              {preview ? (
                <div className="aspect-video w-full max-w-sm overflow-hidden rounded-lg">
                  <MediaVideo stream={preview} mirror />
                </div>
              ) : null}
              <div>
                <Button type="button" variant="outline" size="sm" onClick={() => void testCamera()}>
                  {preview ? 'Stop camera' : 'Test camera'}
                </Button>
              </div>
            </div>
          </SettingsRow>
        </div>
      </SettingsCard>
    </>
  )
}
