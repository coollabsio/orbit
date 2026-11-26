import type { FileBlockActions } from '@orbit/editor/fileActions'
import { SaveToDriveAction } from '@/features/drive/components/SaveToDriveAction'

/** The id of the page file a same-origin file URL points to (`…/pages/:page/files/:file`), or null for any other URL. */
export function pageFileId(url: string): string | null {
  return /\/pages\/[^/]+\/files\/([^/?#]+)(?:[?#].*)?$/.exec(url)?.[1] ?? null
}

/** What the editor's file blocks offer next to a page file: "Save to Drive". Defined once so its identity is stable. */
export const pageFileActions: FileBlockActions = (file) => {
  const id = pageFileId(file.url)
  return id ? <SaveToDriveAction label="Save to Drive" source={{ kind: 'page_file', id }} /> : null
}
