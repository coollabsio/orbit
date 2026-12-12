import { describe, expect, test } from 'bun:test'
import { Schema } from '@tiptap/pm/model'
import { textDirectionDecorations } from './textDirection'

// BlockNote's shape: a container holds one block content node and, for nested blocks, a group of containers.
const schema = new Schema({
  nodes: {
    doc: { content: 'blockGroup' },
    blockGroup: { content: 'blockContainer+' },
    blockContainer: { content: 'blockContent blockGroup?' },
    paragraph: { group: 'blockContent', content: 'text*' },
    codeBlock: { group: 'blockContent', content: 'text*' },
    text: {},
  },
})
const container = (type: string, text: string, children: ReturnType<typeof schema.node>[] = []) =>
  schema.node('blockContainer', null, [
    schema.node(type, null, text ? [schema.text(text)] : []),
    ...(children.length ? [schema.node('blockGroup', null, children)] : []),
  ])

describe('textDirectionDecorations', () => {
  test('gives every block, nested ones too, its own direction, and keeps code left to right', () => {
    const doc = schema.node('doc', null, [
      schema.node('blockGroup', null, [container('paragraph', 'English', [container('paragraph', 'مرحبا')]), container('codeBlock', '// שלום')]),
    ])
    const found = textDirectionDecorations(doc)
      .find()
      .map((decoration) => [doc.nodeAt(decoration.from)?.textContent, (decoration as unknown as { type: { attrs: { dir: string } } }).type.attrs.dir])
    expect(found).toEqual([
      ['English', 'auto'],
      ['مرحبا', 'auto'],
      ['// שלום', 'ltr'],
    ])
  })
})
