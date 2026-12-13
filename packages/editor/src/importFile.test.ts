import { describe, expect, test } from 'bun:test'
import { uploadMarkdownDataImages } from './importFile'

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
