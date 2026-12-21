import { z } from 'zod'

// The field kinds of ask_user (spec §6.2). The id kinds take the id of a live entity the client picks with
// Orbit's own pickers; label takes several.
export const fieldKinds = [
  'text',
  'textarea',
  'select',
  'multiselect',
  'date',
  'confirm',
  'project',
  'member',
  'label',
  'status',
  'priority',
  'task',
  'doc',
] as const

export type AskUserFieldKind = (typeof fieldKinds)[number]

export const priorities = ['none', 'urgent', 'high', 'medium', 'low'] as const

const option = z.object({ value: z.string().min(1).max(200), label: z.string().min(1).max(200) })

export const askUserFieldSchema = z.object({
  name: z
    .string()
    .regex(/^[a-z][a-z0-9_]{0,39}$/)
    .describe('The key of the value in the answer: lower case letters, digits and underscores.'),
  label: z.string().min(1).max(80),
  kind: z.enum(fieldKinds),
  required: z.boolean().optional(),
  placeholder: z.string().max(120).nullish(),
  options: z.array(option).min(1).max(50).nullish().describe('The choices of select and multiselect.'),
  projectId: z.string().nullish().describe('The project whose labels or statuses label and status offer.'),
  default: z.unknown().optional().describe('The value the field starts with.'),
})

export type AskUserField = z.infer<typeof askUserFieldSchema>

export const askUserInputSchema = z.object({
  title: z.string().min(1).max(120),
  message: z.string().max(2000).nullish(),
  // each name keys one value of the answer: two fields of one name would share it
  fields: z
    .array(askUserFieldSchema)
    .min(1)
    .max(12)
    .refine((fields) => new Set(fields.map((field) => field.name)).size === fields.length, { message: 'Each field needs its own name.' }),
})

export type AskUserInput = z.infer<typeof askUserInputSchema>

export type AskUserAnswer = Record<string, unknown>

const datePattern = /^\d{4}-\d{2}-\d{2}$/

function validValue(field: AskUserField, value: unknown): boolean {
  switch (field.kind) {
    case 'confirm':
      return typeof value === 'boolean'
    case 'multiselect':
    case 'label':
      return (
        Array.isArray(value) &&
        value.every((item) => typeof item === 'string' && item !== '') &&
        (field.kind === 'label' || value.every((item) => field.options?.some((o) => o.value === item)))
      )
    case 'select':
      return typeof value === 'string' && (field.options?.some((o) => o.value === value) ?? false)
    case 'priority':
      return typeof value === 'string' && (priorities as readonly string[]).includes(value)
    case 'date':
      return typeof value === 'string' && datePattern.test(value)
    default:
      return typeof value === 'string'
  }
}

function empty(value: unknown): boolean {
  return (
    value === undefined ||
    value === null ||
    (typeof value === 'string' && value.trim() === '') ||
    (Array.isArray(value) && value.length === 0)
  )
}

// validateAnswer checks an answer against the fields: null when it is valid, else the first problem. The server
// runs the same check (assistant.ValidateAnswer) before the model sees the answer.
export function validateAnswer(input: AskUserInput, answer: unknown): string | null {
  if (typeof answer !== 'object' || answer === null || Array.isArray(answer)) return 'The answer is not an object'
  const values = answer as AskUserAnswer
  for (const key of Object.keys(values)) {
    if (!input.fields.some((field) => field.name === key)) return `${key} is not a field`
  }
  for (const field of input.fields) {
    const value = values[field.name]
    if (empty(value)) {
      if (field.required) return `${field.label} is required`
      continue
    }
    if (!validValue(field, value)) return `${field.label} has an invalid value`
  }
  return null
}

/** The answer a form starts with: each field's default, and no for a confirm (an unchecked box is an answer). */
export function initialAnswer(input: AskUserInput): AskUserAnswer {
  return Object.fromEntries(
    input.fields.flatMap((field) => (field.default !== undefined ? [[field.name, field.default]] : field.kind === 'confirm' ? [[field.name, false]] : [])),
  )
}

/** The answer without blank values, so an optional field left empty is not in it. */
export function compactAnswer(answer: AskUserAnswer): AskUserAnswer {
  return Object.fromEntries(Object.entries(answer).filter(([, value]) => !(value === '' || value === null || value === undefined || (Array.isArray(value) && value.length === 0))))
}

/** What a press on Send gives: the answer to send, or the first problem to show. */
export function submitAnswer(input: AskUserInput, values: AskUserAnswer): { answer: AskUserAnswer } | { problem: string } {
  const answer = compactAnswer(values)
  const problem = validateAnswer(input, answer)
  return problem ? { problem } : { answer }
}

/** The words for each priority, as the pickers show them. */
export const priorityNames: Record<string, string> = { none: 'No priority', urgent: 'Urgent', high: 'High', medium: 'Medium', low: 'Low' }
