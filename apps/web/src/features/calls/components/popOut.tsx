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

let root: Root | null = null

export async function popOut() {
  const pip = pictureInPicture()
  if (!pip) return
  if (pip.window) {
    pip.window.focus()
    return
  }
  const win = await pip.requestWindow({ width: 360, height: 240 })
  // The page's styles, so the window looks like the app.
  for (const sheet of [...document.styleSheets]) {
    try {
      const style = win.document.createElement('style')
      style.textContent = [...sheet.cssRules].map((rule) => rule.cssText).join('\n')
      win.document.head.append(style)
    } catch {
      if (sheet.href) {
        const link = win.document.createElement('link')
        link.rel = 'stylesheet'
        link.href = sheet.href
        win.document.head.append(link)
      }
    }
  }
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
