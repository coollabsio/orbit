import { createRoot, type Root } from 'react-dom/client'
import { PopOutCall } from './PopOutCall'

type PictureInPicture = { requestWindow(options: { width: number; height: number }): Promise<Window>; window: Window | null }

export function pictureInPicture(): PictureInPicture | null {
  return (window as unknown as { documentPictureInPicture?: PictureInPicture }).documentPictureInPicture ?? null
}

/** Document Picture-in-Picture (Chrome and Edge): a small call window that stays on top of other apps. */
export function canPopOut(): boolean {
  return pictureInPicture() !== null
}

/**
 * The page's styles, so the window looks like the app. The window has the page's CSP, which blocks a `<style>` with
 * text (without an exception) but allows an empty one: the rules go in through the CSSOM.
 */
function copyStyles(target: Document) {
  for (const sheet of [...document.styleSheets]) {
    let rules: CSSRule[]
    try {
      rules = [...sheet.cssRules]
    } catch {
      // A sheet of another origin: its rules cannot be read.
      if (!sheet.href) continue
      const link = target.createElement('link')
      link.rel = 'stylesheet'
      link.href = sheet.href
      target.head.append(link)
      continue
    }
    const style = target.createElement('style')
    target.head.append(style)
    for (const rule of rules) {
      try {
        style.sheet?.insertRule(rule.cssText, style.sheet.cssRules.length)
      } catch {
        // A rule that `insertRule` refuses (an `@import`) must not lose the ones after it.
      }
    }
  }
}

let root: Root | null = null

export async function popOut() {
  const pip = pictureInPicture()
  if (!pip) return
  if (pip.window) {
    pip.window.focus()
    return
  }
  const win = await pip.requestWindow({ width: 360, height: 240 })
  copyStyles(win.document)
  win.document.documentElement.className = document.documentElement.className
  win.document.body.className = 'bg-black m-0'
  const container = win.document.createElement('div')
  win.document.body.append(container)
  root = createRoot(container)
  root.render(<PopOutCall />)
  win.addEventListener('pagehide', () => {
    root?.unmount()
    root = null
  })
}
