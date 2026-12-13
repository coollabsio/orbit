import { describe, expect, test } from 'bun:test'
import JSZip from 'jszip'
import { checkExpandedSize, ImportError, uploadMarkdownDataImages } from './importFile'

const png = 'data:image/png;base64,iVBORw0KGgo='

describe('uploadMarkdownDataImages', () => {
  test('uploads data images and keeps other Markdown', async () => {
    const markdown = `# Title\n\n**bold** ![a](${png} "t") and ![b](https://x.test/b.png)`
    const result = await uploadMarkdownDataImages(markdown, async (file) => `/files/${file.name}`)
    expect(result).toBe('# Title\n\n**bold** ![a](/files/image-1.png "t") and ![b](https://x.test/b.png)')
  })

  test('leaves out images that fail to upload or are not pictures', async () => {
    const markdown = `x ![a](${png}) y ![b](data:image/svg+xml;base64,PHN2Zz4=) z`
    const result = await uploadMarkdownDataImages(markdown, () => Promise.reject(new Error('no')))
    expect(result).toBe('x  y  z')
  })
})

describe('checkExpandedSize', () => {
  // 4 MB of zeros deflates to a few KB: the archive is small, its content is not.
  const archive = () => {
    const zip = new JSZip()
    zip.file('word/document.xml', new Uint8Array(4_000_000))
    zip.file('word/styles.xml', '<styles/>')
    return zip.generateAsync({ type: 'arraybuffer', compression: 'DEFLATE' })
  }

  test('refuses an archive that expands past the limit', async () => {
    const data = await archive()
    expect(data.byteLength).toBeLessThan(100_000)
    await expect(checkExpandedSize(data, 1_000_000)).rejects.toBeInstanceOf(ImportError)
  })

  test('accepts an archive within the limit', async () => {
    await expect(checkExpandedSize(await archive(), 5_000_000)).resolves.toBeUndefined()
  })

  test('refuses a file that is not an archive', async () => {
    await expect(checkExpandedSize(new TextEncoder().encode('not a zip').buffer, 1_000_000)).rejects.toBeInstanceOf(ImportError)
  })
})
