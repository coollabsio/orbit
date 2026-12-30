import { RnnoiseWorkletNode, loadRnnoise } from '@sapphi-red/web-noise-suppressor'
import rnnoiseWasm from '@sapphi-red/web-noise-suppressor/rnnoise.wasm?url'
import rnnoiseSimdWasm from '@sapphi-red/web-noise-suppressor/rnnoise_simd.wasm?url'
import rnnoiseWorklet from '@sapphi-red/web-noise-suppressor/rnnoiseWorklet.js?url'
import type { CallPlatform } from '@orbit/calls/session'
import type { CallLimits, NoiseMode } from '@orbit/calls/types'
import { readCallPrefs } from './prefs'

/** The browser's WebRTC and media for `CallSession`. */
export const browserPlatform: CallPlatform = {
  createPeerConnection: (config) => new RTCPeerConnection(config),
  getMic,
  getCamera,
  getScreen,
  codecs: (kind) => RTCRtpReceiver.getCapabilities?.(kind)?.codecs ?? [],
}

/** RNNoise's WebAssembly, read once. */
let rnnoise: Promise<ArrayBuffer> | null = null

/**
 * The microphone. `standard` is the browser's own noise suppression; `enhanced` is RNNoise in an AudioWorklet (the
 * browser's filter off, so the two do not fight); `off` keeps only echo cancellation.
 */
async function getMic(mode: NoiseMode): Promise<MediaStream> {
  const { mic } = readCallPrefs()
  const raw = await navigator.mediaDevices.getUserMedia({
    audio: {
      deviceId: mic ? { ideal: mic } : undefined,
      echoCancellation: true,
      autoGainControl: mode !== 'off',
      noiseSuppression: mode === 'standard',
      channelCount: 1,
    },
  })
  if (mode !== 'enhanced') return raw
  try {
    return await withRnnoise(raw)
  } catch (error) {
    // An old browser (no AudioWorklet or WebAssembly SIMD fallback) still gets a call, with its own filter off.
    console.warn('[calls] RNNoise not available', error)
    return raw
  }
}

async function withRnnoise(raw: MediaStream): Promise<MediaStream> {
  rnnoise ??= loadRnnoise({ url: rnnoiseWasm, simdUrl: rnnoiseSimdWasm })
  const wasmBinary = await rnnoise
  // A page policy that refuses WebAssembly fails here. Inside the worklet it would only make the microphone silent.
  await WebAssembly.compile(wasmBinary)
  const context = new AudioContext({ sampleRate: 48_000 })
  try {
    return await filtered(raw, context, wasmBinary)
  } catch (error) {
    void context.close()
    throw error
  }
}

async function filtered(raw: MediaStream, context: AudioContext, wasmBinary: ArrayBuffer): Promise<MediaStream> {
  await context.audioWorklet.addModule(rnnoiseWorklet)
  const source = context.createMediaStreamSource(raw)
  const filter = new RnnoiseWorkletNode(context, { maxChannels: 1, wasmBinary })
  const destination = context.createMediaStreamDestination()
  source.connect(filter).connect(destination)
  const track = destination.stream.getAudioTracks()[0]
  if (!track) throw new Error('no filtered track')
  // Stopping the filtered track stops the microphone and the audio graph too.
  const stop = track.stop.bind(track)
  track.stop = () => {
    stop()
    for (const input of raw.getTracks()) input.stop()
    filter.destroy()
    void context.close()
  }
  return destination.stream
}

function getCamera(limits: CallLimits): Promise<MediaStream> {
  const { camera } = readCallPrefs()
  void limits
  return navigator.mediaDevices.getUserMedia({
    video: {
      deviceId: camera ? { ideal: camera } : undefined,
      width: { ideal: 1280 },
      height: { ideal: 720 },
      frameRate: { ideal: 30, max: 30 },
    },
  })
}

function getScreen(limits: CallLimits, smooth: boolean): Promise<MediaStream> {
  return navigator.mediaDevices.getDisplayMedia({
    video: {
      height: { max: limits.screen_max_height },
      frameRate: { ideal: smooth ? limits.screen_max_fps : Math.min(15, limits.screen_max_fps), max: limits.screen_max_fps },
    },
    // Tab or system audio where the browser offers it; music settings, so the voice filters stay off.
    audio: { echoCancellation: false, noiseSuppression: false, autoGainControl: false },
  })
}
