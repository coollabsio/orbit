import { useState } from 'react'
import { Download } from 'reicon-react'
import { cn } from 'cn'
import { VIEWER_CONTROL } from '@/components/common/viewerControl'
import { buttonVariants } from '@/components/ui/button'

/** `<video>` or `<audio>` on the download URL (the server answers Range requests, so seeking works). A file the browser cannot play shows its download. */
export function MediaViewer({ kind, url, name }: { kind: 'video' | 'audio'; url: string; name: string }) {
  const [failed, setFailed] = useState(false)
  if (failed) {
    return (
      <div role="alert" className="m-auto flex max-w-sm flex-col items-center gap-3 text-center text-sm text-white/80">
        <p>This {kind} cannot be played in the browser. Download it to open it.</p>
        <a href={url} download={name} className={cn(buttonVariants({ variant: 'ghost' }), VIEWER_CONTROL)}>
          <Download /> Download
        </a>
      </div>
    )
  }
  return kind === 'video' ? (
    <video controls autoPlay={false} src={url} aria-label={name} className="m-auto max-h-full max-w-full rounded-md bg-black" onError={() => setFailed(true)} />
  ) : (
    <audio controls src={url} aria-label={name} className="m-auto w-full max-w-lg" onError={() => setFailed(true)} />
  )
}
