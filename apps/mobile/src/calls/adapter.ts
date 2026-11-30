import { mediaDevices, RTCPeerConnection } from 'react-native-webrtc'
import type { CallPlatform } from '@orbit/calls/session'

/**
 * react-native-webrtc for `CallSession`. The OS voice processing (echo cancellation, noise suppression) cleans the
 * microphone; RNNoise is web only for now. The app watches screen shares but does not share: no `getScreen`.
 */
export const nativePlatform: CallPlatform = {
  createPeerConnection: (config) => new RTCPeerConnection(config as ConstructorParameters<typeof RTCPeerConnection>[0]) as unknown as globalThis.RTCPeerConnection,
  getMic: async () =>
    // Native WebRTC turns on its echo cancellation, noise suppression and gain control for a voice track.
    (await mediaDevices.getUserMedia({ audio: true })) as unknown as MediaStream,
  getCamera: async () =>
    (await mediaDevices.getUserMedia({
      video: { facingMode: 'user', width: 1280, height: 720, frameRate: 30 },
    })) as unknown as MediaStream,
}
