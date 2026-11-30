import type { createImageBlockConfig } from '@blocknote/core'
import { ImageBlock, ImagePreview, ResizableFileBlockWrapper, type ReactCustomBlockRenderProps } from '@blocknote/react'
import type { ComponentProps } from 'react'
import { useFileBlockActions } from './fileActions'
import { proxiedImageUrl } from './outsideUrl'

/**
 * BlockNote's image block, with an outside image loading through Orbit. The URL is changed before BlockNote sees it:
 * a `resolveFileUrl` would show the outside URL while it resolves. The stored URL stays as it is. The host's controls
 * lie over the image's top right corner.
 */
export function ProxiedImageBlock(props: ReactCustomBlockRenderProps<typeof createImageBlockConfig>) {
  const { name, url: stored, showPreview } = props.block.props
  const actions = useFileBlockActions({ name, url: stored, kind: 'image' })
  const url = proxiedImageUrl(stored, window.location.origin)
  const shown = url === stored ? props : { ...props, block: { ...props.block, props: { ...props.block.props, url } } }
  if (!actions || !showPreview) return <ImageBlock {...shown} />
  return (
    // BlockNote's own image block, with the controls as a second child of the image's box.
    <ResizableFileBlockWrapper {...(shown as unknown as ComponentProps<typeof ResizableFileBlockWrapper>)}>
      <ImagePreview {...shown} />
      <div data-slot="file-actions" contentEditable={false} style={{ position: 'absolute', top: 8, right: 8 }} onMouseDown={(event) => event.stopPropagation()}>
        {actions}
      </div>
    </ResizableFileBlockWrapper>
  )
}
