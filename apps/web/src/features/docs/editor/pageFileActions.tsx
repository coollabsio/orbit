import { use } from 'react'
import type { FileBlockActions } from '@orbit/editor/fileActions'
import { storedFile } from '@orbit/editor/storedFile'
import { SaveToDriveAction } from '@/features/drive/components/SaveToDriveAction'
import { WorkspaceContext } from '@/features/workspaces/workspaceContext'

/** The round button over an image: on hover or focus with a mouse, always visible on touch. */
const IMAGE_BUTTON = 'size-7 rounded-full bg-black/60 text-white hover:bg-primary hover:text-white focus-visible:opacity-100 hover-fine:opacity-0 hover-fine:[.bn-visual-media-wrapper:hover_&]:opacity-100 dark:hover:bg-primary'

function SaveBlockFile({ file, name, image }: { file: NonNullable<ReturnType<typeof storedFile>>; name: string; image: boolean }) {
  // Optional: read-only previews render without a workspace.
  const workspace = use(WorkspaceContext)?.workspace
  if (file.workspaceId !== workspace?.id) return null
  const source = { kind: file.kind, id: file.id }
  return image ? <SaveToDriveAction iconOnly label={`Save ${name || 'image'} to Drive`} source={source} className={IMAGE_BUTTON} /> : <SaveToDriveAction label="Save to Drive" source={source} />
}

/** What the editor's image and file blocks offer next to an uploaded file: "Save to Drive". Defined once so its identity is stable. */
export const pageFileActions: FileBlockActions = ({ url, name, kind }) => {
  const file = storedFile(url)
  return file ? <SaveBlockFile file={file} name={name} image={kind === 'image'} /> : null
}
