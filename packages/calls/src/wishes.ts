import type { LayerWish } from './types'

/** What shows the call: the small sidebar panel, a popped-out window, the full view, or nothing with video. */
export type CallViewKind = 'panel' | 'popout' | 'full' | 'none'

/**
 * The camera layer this device wants of each other participant, from how big its tile is: the SFU sends no video
 * for a camera that is not shown, and a small tile needs no high layer.
 */
export function layerWishes({
  participants,
  selfId,
  view,
  previewId,
  sharing = false,
}: {
  participants: string[]
  selfId: string | null
  view: CallViewKind
  /** The participant the panel or the pop-out shows. */
  previewId: string | null
  /** A screen share takes the full view: the people are thumbnails. */
  sharing?: boolean
}): Record<string, LayerWish> {
  const others = participants.filter((id) => id !== selfId)
  const wish = (id: string): LayerWish => {
    switch (view) {
      case 'none':
        return 'off'
      case 'panel':
        return id === previewId ? 'l' : 'off'
      case 'popout':
        return id === previewId ? 'm' : 'off'
      case 'full':
        if (sharing) return 'l'
        return others.length <= 2 ? 'h' : others.length <= 6 ? 'm' : 'l'
    }
  }
  return Object.fromEntries(others.map((id) => [id, wish(id)]))
}
