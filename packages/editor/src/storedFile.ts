const UUID = '[0-9a-f]{8}-[0-9a-f]{4}-[0-9a-f]{4}-[0-9a-f]{4}-[0-9a-f]{12}'
const PAGE_FILE = new RegExp(`^/api/v1/workspaces/(${UUID})/pages/${UUID}/files/(${UUID})$`)
const TASK_ATTACHMENT = new RegExp(`^/api/v1/workspaces/(${UUID})/tasks/${UUID}/(?:comments/${UUID}/)?attachments/(${UUID})/download$`)

/** An uploaded file that an image or file block shows: where Orbit holds it. */
export interface StoredFile {
  kind: 'page_file' | 'task_attachment'
  id: string
  workspaceId: string
}

/** The stored file of a block's URL, or null for any URL that is not exactly one of Orbit's own download paths. */
export function storedFile(url: string): StoredFile | null {
  const page = PAGE_FILE.exec(url)
  if (page) return { kind: 'page_file', workspaceId: page[1]!, id: page[2]! }
  const attachment = TASK_ATTACHMENT.exec(url)
  return attachment ? { kind: 'task_attachment', workspaceId: attachment[1]!, id: attachment[2]! } : null
}
