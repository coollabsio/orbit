import type { RemoteMedia } from '@orbit/calls/session'

export type PreviewInput = {
  selfId: string | null
  participants: { id: string; camera: boolean; screen: boolean }[]
  remote: Record<string, RemoteMedia>
  speaking: string[]
  local: { cameraStream: MediaStream | null; screenStream: MediaStream | null }
}

export type Preview = { participantId: string; kind: 'screen' | 'camera'; stream: MediaStream }

/**
 * What the call panel shows above its controls: a screen share first, else the camera of the person who speaks,
 * else the first camera. Remote media wins over this device's own; with no remote video, this device's own share or
 * camera shows. `null` for a voice-only call: the panel stays small.
 */
export function pickPreview({ selfId, participants, remote, speaking, local }: PreviewInput): Preview | null {
  const others = participants.filter((participant) => participant.id !== selfId)
  for (const participant of others) {
    const screen = remote[participant.id]?.screen
    if (participant.screen && screen) return { participantId: participant.id, kind: 'screen', stream: screen }
  }
  const cameras = others.filter((participant) => participant.camera && remote[participant.id]?.main)
  const speaker = cameras.find((participant) => speaking.includes(participant.id)) ?? cameras[0]
  if (speaker) return { participantId: speaker.id, kind: 'camera', stream: remote[speaker.id]!.main! }
  if (selfId && local.screenStream) return { participantId: selfId, kind: 'screen', stream: local.screenStream }
  if (selfId && local.cameraStream) return { participantId: selfId, kind: 'camera', stream: local.cameraStream }
  return null
}
