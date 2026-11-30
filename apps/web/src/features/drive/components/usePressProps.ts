import { useRef, type MouseEvent, type PointerEvent } from 'react'
import type { DriveItem } from '@orbit/api/generated/types.gen'
import type { BrowserViewProps } from './DriveList'

/** A touch that stays down this long opens the item's menu: it is not a tap. */
const LONG_PRESS = 450

/** The press props of a row or card: a mouse click selects and a double click opens; a tap on a touch screen opens. */
export function usePressProps({ onSelect, onOpen }: Pick<BrowserViewProps, 'onSelect' | 'onOpen'>) {
  /** When the last press began, if it was a touch. */
  const touchStart = useRef<number | null>(null)
  return (item: DriveItem) => ({
    onPointerDown: (event: PointerEvent) => {
      touchStart.current = event.pointerType === 'touch' ? event.timeStamp : null
    },
    onClick: (event: MouseEvent) => {
      // The entries of the `…` menu are portaled, but React bubbles their clicks through the row: they leave the
      // selection as it is.
      if (!event.currentTarget.contains(event.target as Node)) return
      onSelect(item, event)
      const tap = touchStart.current !== null && event.timeStamp - touchStart.current < LONG_PRESS
      if (tap) onOpen(item)
    },
    onDoubleClick: (event: MouseEvent) => {
      if (touchStart.current === null && event.currentTarget.contains(event.target as Node)) onOpen(item)
    },
  })
}
