// Turns a document file (Word, Markdown, HTML, plain text) into HTML or Markdown that the editor parses into blocks.
// Embedded images are uploaded as page files: a data URL inside a block would make the document huge.

/** The files "Import" offers. */
export const IMPORT_ACCEPT = '.docx,.md,.markdown,.txt,.html,.htm'

/** Larger files are refused before they are read. */
export const IMPORT_LIMIT = 25_000_000

/** The largest import (its encoded Yjs update): under the server's 1 MiB collab frame and page body limit, with room for the sync header. */
export const IMPORT_SYNC_LIMIT = 1_000_000

export type ImportKind = 'docx' | 'markdown' | 'html' | 'text'

export interface ImportedDocument {
  format: 'html' | 'markdown'
  text: string
}

export type UploadImage = (file: File) => Promise<string>

export class ImportError extends Error {}

/** What the importer does with a file name. Null when it cannot import that file. */
export function importKind(name: string): ImportKind | null {
  const extension = name.slice(name.lastIndexOf('.') + 1).toLowerCase()
  if (extension === 'docx') return 'docx'
  if (extension === 'md' || extension === 'markdown') return 'markdown'
  if (extension === 'html' || extension === 'htm') return 'html'
  if (extension === 'txt') return 'text'
  return null
}

export async function readImportFile(file: File, uploadImage: UploadImage): Promise<ImportedDocument> {
  const kind = importKind(file.name)
  if (!kind) throw new ImportError('Orbit can import Word (.docx), Markdown, HTML and text files.')
  if (file.size > IMPORT_LIMIT) throw new ImportError('The file is larger than 25 MB.')
  if (kind === 'markdown') return { format: 'markdown', text: await uploadMarkdownDataImages(await file.text(), uploadImage) }
  if (kind === 'text') return { format: 'html', text: textToHtml(await file.text()) }
  const html = kind === 'docx' ? await docxToHtml(await file.arrayBuffer()) : await file.text()
  return { format: 'html', text: await uploadDataImages(html, uploadImage) }
}

/** A Word file can expand to at most this many bytes. A small archive can hold gigabytes of repeated XML. */
export const DOCX_EXPANDED_LIMIT = 100_000_000

/** Word to HTML. Images stay data URLs (`uploadDataImages` uploads them). */
export async function docxToHtml(data: ArrayBuffer): Promise<string> {
  await checkExpandedSize(data, DOCX_EXPANDED_LIMIT)
  const { default: mammoth } = await import('mammoth')
  try {
    return (await mammoth.convertToHtml({ arrayBuffer: data })).value
  } catch {
    throw new ImportError('The file is not a Word document Orbit can read.')
  }
}

/** The JSZip stream of one entry. `internalStream` is public in JSZip but missing from its types. */
interface EntryStream {
  on(event: 'data', callback: (chunk: Uint8Array) => void): EntryStream
  on(event: 'end', callback: () => void): EntryStream
  on(event: 'error', callback: (error: Error) => void): EntryStream
  pause(): EntryStream
  resume(): EntryStream
}

/**
 * Throws an `ImportError` when the archive's entries expand to more than `limit` bytes. It inflates each entry and
 * counts the bytes, and stops at the limit: the sizes in the archive's directory can lie.
 */
export async function checkExpandedSize(data: ArrayBuffer, limit: number): Promise<void> {
  const { default: JSZip } = await import('jszip')
  let zip: InstanceType<typeof JSZip>
  try {
    zip = await JSZip.loadAsync(data)
  } catch {
    throw new ImportError('The file is not a Word document Orbit can read.')
  }
  let total = 0
  for (const entry of Object.values(zip.files)) {
    if (entry.dir) continue
    const stream = (entry as unknown as { internalStream(type: 'uint8array'): EntryStream }).internalStream('uint8array')
    await new Promise<void>((resolve, reject) => {
      stream
        .on('data', (chunk) => {
          total += chunk.byteLength
          if (total <= limit) return
          stream.pause()
          reject(new ImportError('The Word document is too large to open.'))
        })
        .on('end', resolve)
        .on('error', () => reject(new ImportError('The file is not a Word document Orbit can read.')))
        .resume()
    })
  }
}

/** Paragraphs at blank lines, line breaks inside them. */
export function textToHtml(text: string): string {
  return text
    .replace(/\r\n?/g, '\n')
    .split(/\n{2,}/)
    .filter((paragraph) => paragraph.trim() !== '')
    .map((paragraph) => `<p>${escapeHtml(paragraph).replace(/\n/g, '<br>')}</p>`)
    .join('')
}

/**
 * Uploads each `data:` image and points it at the page file. An image that fails to upload, or that is not a PNG,
 * JPEG, GIF or WebP picture, is left out.
 */
export async function uploadDataImages(html: string, uploadImage: UploadImage): Promise<string> {
  const doc = new DOMParser().parseFromString(html, 'text/html')
  const images = [...doc.querySelectorAll('img')].filter((image) => image.getAttribute('src')?.startsWith('data:'))
  if (images.length === 0) return html
  let index = 0
  for (const image of images) {
    const file = dataUrlFile(image.getAttribute('src') ?? '', `image-${++index}`)
    const url = file ? await uploadImage(file).catch(() => null) : null
    if (url) image.setAttribute('src', url)
    else image.remove()
  }
  return doc.body.innerHTML
}

/** `uploadDataImages` for Markdown: each `![alt](data:…)` image points at its page file, or is left out. */
export async function uploadMarkdownDataImages(markdown: string, uploadImage: UploadImage): Promise<string> {
  const pattern = /!\[[^\]]*\]\(\s*(data:[^)\s]*)(?:\s+"[^"]*")?\s*\)/g
  const matches = [...markdown.matchAll(pattern)]
  if (matches.length === 0) return markdown
  let result = ''
  let last = 0
  let index = 0
  for (const match of matches) {
    const [image, src = ''] = match
    const file = dataUrlFile(src, `image-${++index}`)
    const url = file ? await uploadImage(file).catch(() => null) : null
    result += markdown.slice(last, match.index) + (url ? image.replace(src, url) : '')
    last = match.index + image.length
  }
  return result + markdown.slice(last)
}

function dataUrlFile(url: string, name: string): File | null {
  const match = /^data:(image\/(?:png|jpeg|gif|webp));base64,(.*)$/is.exec(url)
  if (!match) return null
  const [, type = '', data = ''] = match
  let binary: string
  try {
    binary = atob(data.replace(/\s/g, ''))
  } catch {
    return null
  }
  const bytes = Uint8Array.from(binary, (char) => char.charCodeAt(0))
  const extension = type.slice('image/'.length).replace('jpeg', 'jpg')
  return new File([bytes], `${name}.${extension}`, { type })
}

function escapeHtml(text: string): string {
  return text.replace(/&/g, '&amp;').replace(/</g, '&lt;').replace(/>/g, '&gt;')
}
