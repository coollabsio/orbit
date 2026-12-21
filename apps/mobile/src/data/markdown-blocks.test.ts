import { expect, test } from 'bun:test'

import { linkRoute, parseInline, parseMarkdown } from './markdown-blocks'

test('inline marks: strong, emphasis, code, strike, links and bare URLs', () => {
  expect(parseInline('Plain **bold** and *soft* and `code` and ~~gone~~')).toEqual([
    { type: 'text', text: 'Plain ' },
    { type: 'strong', children: [{ type: 'text', text: 'bold' }] },
    { type: 'text', text: ' and ' },
    { type: 'em', children: [{ type: 'text', text: 'soft' }] },
    { type: 'text', text: ' and ' },
    { type: 'code', text: 'code' },
    { type: 'text', text: ' and ' },
    { type: 'strike', children: [{ type: 'text', text: 'gone' }] },
  ])
  expect(parseInline('See [ENG-12](/tasks/abc) or https://example.com/a.')).toEqual([
    { type: 'text', text: 'See ' },
    { type: 'link', href: '/tasks/abc', children: [{ type: 'text', text: 'ENG-12' }] },
    { type: 'text', text: ' or ' },
    { type: 'link', href: 'https://example.com/a', children: [{ type: 'text', text: 'https://example.com/a' }] },
    { type: 'text', text: '.' },
  ])
  // marks nest; code keeps its stars; a snake_case word is no emphasis; a lone star is text
  expect(parseInline('**a *b***')).toEqual([{ type: 'strong', children: [{ type: 'text', text: 'a ' }, { type: 'em', children: [{ type: 'text', text: 'b' }] }] }])
  expect(parseInline('`**x**`')).toEqual([{ type: 'code', text: '**x**' }])
  expect(parseInline('due_at and 2 * 3')).toEqual([{ type: 'text', text: 'due_at and 2 * 3' }])
  expect(parseInline('_word_')).toEqual([{ type: 'em', children: [{ type: 'text', text: 'word' }] }])
})

test('blocks: headings, paragraphs, rules, quotes and fenced code', () => {
  const blocks = parseMarkdown('## Due this week\n\nTwo tasks.\nOne is late.\n\n---\n\n> Quoted **text**\n\n```ts\nconst a = 1\n\nconst b = 2\n```')
  expect(blocks).toEqual([
    { type: 'heading', level: 2, inline: [{ type: 'text', text: 'Due this week' }] },
    { type: 'paragraph', inline: [{ type: 'text', text: 'Two tasks.\nOne is late.' }] },
    { type: 'rule' },
    { type: 'quote', blocks: [{ type: 'paragraph', inline: [{ type: 'text', text: 'Quoted ' }, { type: 'strong', children: [{ type: 'text', text: 'text' }] }] }] },
    { type: 'code', lang: 'ts', text: 'const a = 1\n\nconst b = 2' },
  ])
  // a fence the stream has not closed yet shows what came so far
  expect(parseMarkdown('```\nhalf')).toEqual([{ type: 'code', lang: '', text: 'half' }])
})

test('lists: bullets, numbers, tasks, nesting and continuation lines', () => {
  const blocks = parseMarkdown('1. First\n2. Second\n   - inner *one*\n   - [x] done\n\n3. Third\n   goes on\n\n- [ ] open')
  expect(blocks).toEqual([
    {
      type: 'list',
      ordered: true,
      start: 1,
      items: [
        { checked: null, inline: [{ type: 'text', text: 'First' }], children: [] },
        {
          checked: null,
          inline: [{ type: 'text', text: 'Second' }],
          children: [
            {
              type: 'list',
              ordered: false,
              start: 1,
              items: [
                { checked: null, inline: [{ type: 'text', text: 'inner ' }, { type: 'em', children: [{ type: 'text', text: 'one' }] }], children: [] },
                { checked: true, inline: [{ type: 'text', text: 'done' }], children: [] },
              ],
            },
          ],
        },
        { checked: null, inline: [{ type: 'text', text: 'Third goes on' }], children: [] },
      ],
    },
    { type: 'list', ordered: false, start: 1, items: [{ checked: false, inline: [{ type: 'text', text: 'open' }], children: [] }] },
  ])
  expect(parseMarkdown('3) Third\n4) Fourth')).toMatchObject([{ type: 'list', ordered: true, start: 3 }])
})

test('tables: a header, its rows, and cells with marks', () => {
  expect(parseMarkdown('| Task | Due |\n| --- | :-: |\n| **ENG-1** | Fri |\n| ENG-2 |')).toEqual([
    {
      type: 'table',
      header: [[{ type: 'text', text: 'Task' }], [{ type: 'text', text: 'Due' }]],
      rows: [
        [[{ type: 'strong', children: [{ type: 'text', text: 'ENG-1' }] }], [{ type: 'text', text: 'Fri' }]],
        [[{ type: 'text', text: 'ENG-2' }], []],
      ],
    },
  ])
  // a pipe without a separator line is a paragraph
  expect(parseMarkdown('a | b')).toEqual([{ type: 'paragraph', inline: [{ type: 'text', text: 'a | b' }] }])
})

test('linkRoute opens Orbit paths in the app and other links outside', () => {
  const server = 'https://orbit.example.com'
  expect(linkRoute('/tasks/t1', server)).toEqual({ route: '/tasks/t1' })
  expect(linkRoute('https://orbit.example.com/views/v1', server)).toEqual({ route: '/tasks/view/v1' })
  expect(linkRoute('https://example.com/a', server)).toEqual({ url: 'https://example.com/a' })
  expect(linkRoute('javascript:alert(1)', server)).toBeNull()
  // a path the app has no screen for opens on the server
  expect(linkRoute('/nowhere/x', server)).toEqual({ url: 'https://orbit.example.com/nowhere/x' })
})
