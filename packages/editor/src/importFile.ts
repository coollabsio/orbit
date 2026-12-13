// Turns a document file (Word, Markdown, HTML, plain text) into HTML or Markdown that the editor parses into blocks.
// Embedded images are uploaded as page files: a data URL inside a block would make the document huge.

/** The files "Import" offers. */
export const IMPORT_ACCEPT = '.docx,.md,.markdown,.txt,.html,.htm'

/** Larger files are refused before they are read. */
export const IMPORT_LIMIT = 25_000_000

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

/** Word to HTML. Images stay data URLs (`uploadDataImages` uploads them). */
export async function docxToHtml(data: ArrayBuffer): Promise<string> {
  const { default: mammoth } = await import('mammoth')
  try {
    return (await mammoth.convertToHtml({ arrayBuffer: data })).value
  } catch {
    throw new ImportError('The file is not a Word document Orbit can read.')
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
