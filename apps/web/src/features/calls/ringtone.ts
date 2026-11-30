/** The ring of an incoming call: two soft tones every two seconds, made with Web Audio (no sound file). */

let context: AudioContext | null = null
let timer: ReturnType<typeof setInterval> | null = null

function ring() {
  context ??= new AudioContext()
  const now = context.currentTime
  for (const [frequency, start] of [
    [660, 0],
    [880, 0.18],
  ] as const) {
    const oscillator = context.createOscillator()
    const gain = context.createGain()
    oscillator.type = 'sine'
    oscillator.frequency.value = frequency
    gain.gain.setValueAtTime(0, now + start)
    gain.gain.linearRampToValueAtTime(0.18, now + start + 0.02)
    gain.gain.exponentialRampToValueAtTime(0.001, now + start + 0.5)
    oscillator.connect(gain).connect(context.destination)
    oscillator.start(now + start)
    oscillator.stop(now + start + 0.55)
  }
}

export function startRing() {
  if (timer || typeof window === 'undefined' || typeof AudioContext === 'undefined') return
  try {
    ring()
  } catch {
    // A browser that blocks audio before a click: the ring card still shows.
  }
  timer = setInterval(() => {
    try {
      ring()
    } catch {
      // As above.
    }
  }, 2000)
}

export function stopRing() {
  if (timer) clearInterval(timer)
  timer = null
}
