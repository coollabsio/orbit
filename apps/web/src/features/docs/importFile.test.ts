import { describe, expect, mock, test } from 'bun:test'
import { dirname, join } from 'node:path'
import JSZip from 'jszip'
import { importKind, readImportFile, textToHtml } from '@orbit/editor/importFile'

// Bun loads mammoth's Node build, which reads a path or a Buffer. Vite ships its browser build (the package's
// `browser` field), which reads the ArrayBuffer the app passes: use that one here too.
const mammothDir = join(dirname(require.resolve('mammoth')), '..')
mock.module(join(mammothDir, 'lib/unzip.js'), () => require(join(mammothDir, 'browser/unzip.js')))

// One pixel PNG.
const PIXEL = 'iVBORw0KGgoAAAANSUhEUgAAAAEAAAABCAYAAAAfFcSJAAAADUlEQVR42mP8z8BQDwAEhQGAhKmMIQAAAABJRU5ErkJggg=='

/** The smallest Word file: one heading and one right-to-left paragraph. */
async function docx(): Promise<File> {
  const zip = new JSZip()
  zip.file(
    '[Content_Types].xml',
    '<?xml version="1.0"?><Types xmlns="http://schemas.openxmlformats.org/package/2006/content-types">' +
      '<Default Extension="rels" ContentType="application/vnd.openxmlformats-package.relationships+xml"/>' +
      '<Override PartName="/word/document.xml" ContentType="application/vnd.openxmlformats-officedocument.wordprocessingml.document.main+xml"/></Types>',
  )
  zip.file(
    '_rels/.rels',
    '<?xml version="1.0"?><Relationships xmlns="http://schemas.openxmlformats.org/package/2006/relationships">' +
      '<Relationship Id="r1" Type="http://schemas.openxmlformats.org/officeDocument/2006/relationships/officeDocument" Target="word/document.xml"/></Relationships>',
  )
  zip.file(
    'word/document.xml',
    '<?xml version="1.0"?><w:document xmlns:w="http://schemas.openxmlformats.org/wordprocessingml/2006/main"><w:body>' +
      '<w:p><w:pPr><w:pStyle w:val="Heading1"/></w:pPr><w:r><w:t>Plan</w:t></w:r></w:p>' +
      '<w:p><w:r><w:rPr><w:b/></w:rPr><w:t>مرحبا</w:t></w:r></w:p></w:body></w:document>',
  )
  const bytes = await zip.generateAsync({ type: 'uint8array' })
  return new File([bytes], 'Plan.docx')
}

const noUpload = () => Promise.reject(new Error('no upload expected'))

describe('readImportFile', () => {
  test('turns a Word file into HTML with its heading and formatting', async () => {
    expect(await readImportFile(await docx(), noUpload)).toEqual({ format: 'html', text: '<h1>Plan</h1><p><strong>مرحبا</strong></p>' })
  })

  test('uploads embedded pictures and leaves out the ones it cannot keep', async () => {
    const uploaded: string[] = []
    const html = `<p>a</p><img src="data:image/png;base64,${PIXEL}"><img src="data:image/svg+xml;base64,PHN2Zy8+">`
    const result = await readImportFile(new File([html], 'page.html'), async (file) => {
      uploaded.push(`${file.name} ${file.type} ${file.size}`)
      return '/api/files/1'
    })
    expect(uploaded).toEqual(['image-1.png image/png 70'])
    expect(result).toEqual({ format: 'html', text: '<p>a</p><img src="/api/files/1">' })
  })

  test('keeps Markdown as Markdown and escapes plain text', async () => {
    expect(await readImportFile(new File(['# Title'], 'notes.MD'), noUpload)).toEqual({ format: 'markdown', text: '# Title' })
    expect(textToHtml('a <b>\r\nline\n\n\nnext')).toBe('<p>a &lt;b&gt;<br>line</p><p>next</p>')
  })

  test('refuses other files', async () => {
    expect(importKind('slides.pptx')).toBeNull()
    expect(readImportFile(new File(['x'], 'slides.pptx'), noUpload)).rejects.toThrow('Word (.docx)')
  })
})
