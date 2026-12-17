// Writes the files the Go server embeds from the catalog: its JSON Schema (show_ui validates against it), its
// prompt (part of the system prompt) and the ask_user input schema. `just assistant-catalog-check` runs this into a
// temporary folder and compares.
import { mkdirSync, writeFileSync } from 'node:fs'
import { join, resolve } from 'node:path'
import { z } from 'zod'
import { actions, catalog, promptRules, specSchema } from '../src/catalog'
import { askUserInputSchema } from '../src/fields'

const out = resolve(process.argv[2] ?? join(import.meta.dir, '../../../server/internal/assistant/catalog'))
mkdirSync(out, { recursive: true })
const json = (value: unknown) => JSON.stringify(value, null, 2) + '\n'
writeFileSync(join(out, 'catalog.schema.json'), json(z.toJSONSchema(specSchema, { io: 'input', reused: 'ref' })))
// json-render's own prompt teaches its streaming format, state and sample data; keep only its component list.
const full = catalog.prompt()
const start = full.indexOf('AVAILABLE COMPONENTS')
const end = full.indexOf('AVAILABLE ACTIONS')
if (start < 0 || end < start) throw new Error('the json-render prompt changed: update generate.ts')
const actionList = Object.entries(actions)
  .map(([name, action]) => `- ${name}: ${action.description} Params: ${JSON.stringify(z.toJSONSchema(action.params).properties)}`)
  .join('\n')
writeFileSync(
  join(out, 'catalog.prompt.md'),
  `${promptRules}\n\n${full.slice(start, end).trim()}\n\nACTIONS:\n\n${actionList}\n`,
)
writeFileSync(join(out, 'ask_user.schema.json'), json(z.toJSONSchema(askUserInputSchema, { io: 'input' })))
console.log(out)
