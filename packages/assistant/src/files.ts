/** The files a member gives the assistant: what it reads, how many, and how a message lists them. */

export const maxMessageFiles = 5

const imageTypes = ['image/png', 'image/jpeg', 'image/gif', 'image/webp']
const textExtensions = ['.txt', '.md', '.markdown', '.csv', '.json', '.log', '.yaml', '.yml']

/** The `accept` of a file picker: the types the assistant reads. */
export const acceptedFileTypes = [...imageTypes, 'application/pdf', 'text/*', 'application/json', ...textExtensions].join(',')

export const isImage = (mediaType: string) => imageTypes.includes(mediaType)

function readable(file: { name: string; type: string }): boolean {
  const type = file.type.toLowerCase()
  if (isImage(type) || type === 'application/pdf' || type === 'application/json' || type.startsWith('text/')) return true
  // pickers name text files differently (`application/yaml`, `application/x-markdown`): the extension the picker
  // offers decides, and the server checks that the bytes are text
  const name = file.name.toLowerCase()
  return textExtensions.some((ext) => name.endsWith(ext))
}

/** Why a file cannot be attached to a message that already has `count` files, or null when it can. */
export function fileRefusal(file: { name: string; type: string }, count: number): string | null {
  if (count >= maxMessageFiles) return `A message holds at most ${maxMessageFiles} files.`
  return readable(file) ? null : 'The assistant reads images, PDFs and text files.'
}

export function fileSize(bytes: number): string {
  if (bytes < 1000) return `${bytes} B`
  if (bytes < 1_000_000) return `${Math.round(bytes / 1000)} KB`
  return `${(bytes / 1_000_000).toFixed(1)} MB`
}

export type MessageFile = { url: string; mediaType: string; name: string }

/** The file parts of a message, in order. */
export function messageFiles(message: { parts: readonly unknown[] }): MessageFile[] {
  const out: MessageFile[] = []
  for (const part of message.parts) {
    const p = part as { type?: string; url?: string; mediaType?: string; filename?: string }
    if (p.type === 'file' && typeof p.url === 'string') out.push({ url: p.url, mediaType: p.mediaType ?? '', name: p.filename || 'File' })
  }
  return out
}

export type OutgoingFile = { type: 'file'; mediaType: string; url: string; filename?: string }

/** The member's message as useChat's sendMessage takes it: a message of files only has no text part. */
export function outgoingMessage<F extends OutgoingFile>(text: string, files: F[]): { text: string; files: F[] } | { files: F[] } {
  return text ? { text, files } : { files }
}
