import { describe, expect, test } from 'bun:test'
import { Schema, type Node } from '@tiptap/pm/model'
import { EditorState, TextSelection } from '@tiptap/pm/state'
import type { DecorationSet } from '@tiptap/pm/view'
import { textDirectionDecorations, updateTextDirection } from './textDirection'

// BlockNote's shape: a container holds one block content node and, for nested blocks, a group of containers.
const schema = new Schema({
  nodes: {
    doc: { content: 'blockGroup' },
    blockGroup: { content: 'blockContainer+' },
    blockContainer: { content: 'blockContent blockGroup?' },
    paragraph: { group: 'blockContent', content: 'text*' },
    codeBlock: { group: 'blockContent', content: 'text*' },
    table: { group: 'blockContent', content: 'tableRow+' },
    tableRow: { content: 'tableCell+' },
    tableCell: { content: 'tableParagraph' },
    tableParagraph: { content: 'text*' },
    file: { group: 'blockContent', atom: true },
    text: {},
  },
})
const paragraph = (text: string) => schema.node('paragraph', null, text ? [schema.text(text)] : [])
const container = (content: Node, children: Node[] = []) =>
  schema.node('blockContainer', null, [content, ...(children.length ? [schema.node('blockGroup', null, children)] : [])])
const page = (...blocks: Node[]) => schema.node('doc', null, [schema.node('blockGroup', null, blocks)])

/** Each decorated block's text and `dir`, in page order. */
const decorated = (set: DecorationSet, doc: Node) =>
  set.find().sort((a, b) => a.from - b.from).map((decoration) => [doc.nodeAt(decoration.from)?.textContent, (decoration as unknown as { type: { attrs: { dir: string } } }).type.attrs.dir])
const spans = (set: DecorationSet) => set.find().map((decoration) => `${decoration.from}-${decoration.to}`).sort()

describe('textDirectionDecorations', () => {
  test('marks only text blocks with right-to-left letters, nested ones and table cells too; not code or UI blocks', () => {
    const cell = (text: string) => schema.node('tableCell', null, [schema.node('tableParagraph', null, [schema.text(text)])])
    const table = schema.node('table', null, [schema.node('tableRow', null, [cell('عربي'), cell('two')])])
    const doc = page(
      container(paragraph('English'), [container(paragraph('مرحبا')), container(paragraph('English with שלום inside'))]),
      container(schema.node('codeBlock', null, [schema.text('// שלום')])),
      container(table),
      container(schema.node('file')),
    )
    expect(decorated(textDirectionDecorations(doc), doc)).toEqual([
      ['مرحبا', 'auto'],
      ['English with שלום inside', 'auto'],
      ['عربي', 'auto'],
    ])
  })
})

describe('updateTextDirection', () => {
  test('after any edit, gives the same blocks as a rebuild of the whole page', () => {
    const words = ['abc', 'مرحبا', 'שלום', 'x', '']
    let seed = 7
    const random = (n: number) => {
      seed = (seed * 1103515245 + 12345) % 2 ** 31
      return seed % n
    }
    let state = EditorState.create({ doc: page(...words.map((word) => container(paragraph(word), [container(paragraph(word + ' child'))]))) })
    let set = textDirectionDecorations(state.doc)
    for (let round = 0; round < 600; round++) {
      const tr = state.tr
      const positions: number[] = []
      tr.doc.descendants((node, pos) => {
        if (node.isTextblock) for (let at = pos + 1; at <= pos + 1 + node.content.size; at++) positions.push(at)
      })
      const at = positions[random(positions.length)]!
      const action = random(7)
      if (action === 0) tr.insertText(words[random(words.length)] || 'q', at)
      else if (action === 1) tr.delete(at, Math.min(at + 1 + random(3), tr.doc.content.size))
      else if (action === 2) tr.split(at, 2)
      else if (action === 3) {
        const other = positions[random(positions.length)]!
        tr.setSelection(TextSelection.create(tr.doc, Math.min(at, other), Math.max(at, other))).deleteSelection()
      } else if (action === 4) tr.replaceWith(0, tr.doc.content.size, page(container(paragraph(words[random(words.length)]!))).content)
      else if (action === 5) {
        // Yjs: an edit arrives as one replacement of the whole page, which keeps the unchanged nodes.
        const remote = state.tr.insertText(words[random(words.length)] || 'q', at)
        tr.replaceWith(0, tr.doc.content.size, remote.doc.content)
      } else tr.insertText(' ', at)
      set = updateTextDirection(set, tr)
      state = state.apply(tr)
      expect(spans(set)).toEqual(spans(textDirectionDecorations(state.doc)))
    }
  })
})
