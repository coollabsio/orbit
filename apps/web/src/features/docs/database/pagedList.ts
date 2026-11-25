import { useEffect, useLayoutEffect, useState, type RefObject } from 'react'
import { useVirtualizer } from '@tanstack/react-virtual'
import { pageToLoad, rowAt, type RowWindow } from '@orbit/database/pages'

interface PagedVirtualizerOptions {
  window: RowWindow
  /** The page's scroller; `null` in a block, where the loaded rows render in the flow and "Load more" adds a page. */
  scrollElement: HTMLElement | null
  /** The element the slots start in: the virtualizer needs its offset in the scroller. */
  body: RefObject<HTMLElement | null>
  estimateSize: number
  /** Slots per virtual line (the cards of a gallery row). */
  lanes?: number
  onLoad: (which: 'next' | 'previous' | null) => void
}

/**
 * A virtualizer over the slots of a row window in the page's scroller: the scroll area holds every matching row
 * (`window.count`), and the lines on screen load the next or previous page when they come near the loaded edge.
 */
export function usePagedVirtualizer({ window, scrollElement, body, estimateSize, lanes = 1, onLoad }: PagedVirtualizerOptions) {
  // The slots start below the page header and the view toolbar: the virtualizer needs that offset.
  const [scrollMargin, setScrollMargin] = useState(0)
  useLayoutEffect(() => {
    const element = body.current
    if (!scrollElement || !element) return
    const measure = () => setScrollMargin(element.getBoundingClientRect().top - scrollElement.getBoundingClientRect().top + scrollElement.scrollTop)
    measure()
    const observer = new ResizeObserver(measure)
    if (scrollElement.firstElementChild) observer.observe(scrollElement.firstElementChild)
    return () => observer.disconnect()
  }, [scrollElement, body])

  const virtualizer = useVirtualizer({
    count: Math.ceil(window.count / lanes),
    getScrollElement: () => scrollElement,
    estimateSize: () => estimateSize,
    getItemKey: (index) => (lanes === 1 ? (rowAt(window, index)?.id ?? `slot:${index}`) : `line:${index}`),
    overscan: 12,
    scrollMargin,
  })
  const items = virtualizer.getVirtualItems()
  const first = (items[0]?.index ?? 0) * lanes
  const last = ((items.at(-1)?.index ?? 0) + 1) * lanes - 1
  const which = scrollElement && items.length > 0 ? pageToLoad(window, first, last) : null
  useEffect(() => {
    onLoad(which)
    // A loaded page changes the window: the effect runs again and loads the next one while the screen is still past it.
  }, [which, window.offset, window.rows.length, onLoad])
  return { virtualizer, scrollMargin }
}

/** Each loaded row's slot: its index among `window.count` (the grid's row index, the keyboard's moves). */
export function slotsOf(window: RowWindow): Map<string, number> {
  const natural = window.count - window.top.length - window.bottom.length
  return new Map([
    ...window.top.map((row, index) => [row.id, index] as const),
    ...window.rows.map((row, index) => [row.id, window.top.length + window.offset + index] as const),
    ...window.bottom.map((row, index) => [row.id, window.top.length + natural + index] as const),
  ])
}
