import { useEffect, useRef } from 'react'
import { cn } from 'cn'

/** A `<video>` for a MediaStream. Remote audio plays through `CallAudio`, so this one is always muted. */
export function MediaVideo({ stream, mirror, fit = 'cover', className }: { stream: MediaStream; mirror?: boolean; fit?: 'cover' | 'contain'; className?: string }) {
  const ref = useRef<HTMLVideoElement>(null)
  useEffect(() => {
    const video = ref.current
    if (!video) return
    video.srcObject = stream
    void video.play().catch(() => {})
    return () => {
      video.srcObject = null
    }
  }, [stream])
  return (
    <video
      ref={ref}
      autoPlay
      playsInline
      muted
      className={cn('size-full bg-black', fit === 'cover' ? 'object-cover' : 'object-contain', mirror && '-scale-x-100', className)}
    />
  )
}

/** Plays the audio of every remote device. One hidden `<audio>` each, mounted once for the whole call. */
export function CallAudio({ streams, speaker }: { streams: MediaStream[]; speaker?: string }) {
  return (
    <div hidden>
      {streams.map((stream) => (
        <RemoteAudio key={stream.id} stream={stream} speaker={speaker} />
      ))}
    </div>
  )
}

function RemoteAudio({ stream, speaker }: { stream: MediaStream; speaker?: string }) {
  const ref = useRef<HTMLAudioElement>(null)
  useEffect(() => {
    const audio = ref.current
    if (!audio) return
    audio.srcObject = stream
    void audio.play().catch(() => {})
    return () => {
      audio.srcObject = null
    }
  }, [stream])
  useEffect(() => {
    const audio = ref.current as (HTMLAudioElement & { setSinkId?: (id: string) => Promise<void> }) | null
    // '' is the system default: it moves a call back from a speaker chosen before.
    void audio?.setSinkId?.(speaker ?? '').catch(() => {})
  }, [speaker])
  return <audio ref={ref} autoPlay />
}
