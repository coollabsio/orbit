import { useState, type FormEvent, type ReactNode } from 'react'
import type { AssistantCapabilities, AssistantModelBody } from '@orbit/api/generated/types.gen'
import { ApiProblem } from '@orbit/api/problem'
import { keepsSavedKey, modelRequestBody } from '@orbit/assistant'
import { InfoTip } from '@/components/common/InfoTip'
import { Button } from '@/components/ui/button'
import { Field, FieldLabel } from '@/components/ui/field'
import { Input } from '@/components/ui/input'
import { PasswordInput } from '@/components/ui/password-input'
import { Select, SelectContent, SelectItem, SelectTrigger, SelectValue } from '@/components/ui/select'
import { FieldGrid, RequiredMark } from '@/features/settings/components/SettingsParts'

export type SavedModel = { provider: string; base_url: string; model: string; has_key: boolean; key_hint: string }

const PROVIDERS = [
  { value: 'anthropic', label: 'Anthropic' },
  { value: 'openai', label: 'OpenAI' },
  { value: 'openai_compatible', label: 'OpenAI-compatible' },
]

const MODEL_PLACEHOLDER: Record<string, string> = { anthropic: 'claude-sonnet-5-5', openai: 'Model ID', openai_compatible: 'llama3.1' }

/** The server's words for a refused save or test. */
export function problemText(error: unknown, fallback: string): string {
  return error instanceof ApiProblem && error.detail ? error.detail : fallback
}

/** What a passed test found: tools always (the server refuses a model without them), images and PDFs when read. */
export function connectedText(capabilities: AssistantCapabilities): string {
  const extras = [capabilities.images && 'images', capabilities.pdfs && 'PDFs'].filter(Boolean)
  return `Connected — tools supported${extras.length ? `, reads ${extras.join(' and ')}` : ''}`
}

type TestState = { kind: 'idle' } | { kind: 'testing' } | { kind: 'passed'; text: string } | { kind: 'failed'; text: string }

/**
 * A provider, model and key. The saved key never comes back: the field shows its last characters as a hint, and
 * left empty it keeps the key. **Test connection** tries the form as it is, with the saved key when the field is
 * empty.
 */
export function ModelForm({
  idPrefix,
  saved,
  saving,
  submitLabel = 'Save',
  onSave,
  onTest,
  onRemoveKey,
  children,
  publicOnly = false,
}: {
  idPrefix: string
  saved: SavedModel
  saving: boolean
  submitLabel?: string
  onSave: (body: AssistantModelBody) => void
  onTest: (body: AssistantModelBody) => Promise<AssistantCapabilities>
  /** Absent: no Remove key button. */
  onRemoveKey?: () => void
  /** Rows under the fields, such as limits. */
  children?: ReactNode
  /** A workspace's own model: the server accepts only an https server on the public internet. */
  publicOnly?: boolean
}) {
  const [draft, setDraft] = useState({ provider: saved.provider || 'anthropic', base_url: saved.base_url, model: saved.model, api_key: '' })
  const [test, setTest] = useState<TestState>({ kind: 'idle' })
  const set = (field: keyof typeof draft) => (value: string) => {
    setDraft((current) => ({ ...current, [field]: value }))
    setTest({ kind: 'idle' })
  }
  const compatible = draft.provider === 'openai_compatible'
  // an empty key field keeps the saved key: the body leaves api_key out
  const body = () => modelRequestBody(draft) as AssistantModelBody
  const runTest = async () => {
    setTest({ kind: 'testing' })
    try {
      setTest({ kind: 'passed', text: connectedText(await onTest(body())) })
    } catch (error) {
      setTest({ kind: 'failed', text: problemText(error, 'The connection test failed.') })
    }
  }
  const submit = (event: FormEvent) => {
    event.preventDefault()
    onSave(body())
  }
  // a saved key goes only to the provider and server it was saved for: another one needs the key again
  const keptKey = keepsSavedKey(saved, draft)
  const keyHint = keptKey
    ? `Saved key ${saved.key_hint}. Leave empty to keep it.`
    : saved.has_key
      ? 'Enter the key again for this server, or remove it'
      : compatible
        ? 'Optional for a local server'
        : ''
  return (
    <form onSubmit={submit} className="flex flex-col gap-4">
      <FieldGrid>
        <Field>
          <FieldLabel htmlFor={`${idPrefix}-provider`}>Provider <RequiredMark /></FieldLabel>
          <Select items={PROVIDERS} value={draft.provider} onValueChange={(value) => set('provider')(String(value))}>
            <SelectTrigger id={`${idPrefix}-provider`} aria-label="Provider" className="w-full"><SelectValue /></SelectTrigger>
            <SelectContent>
              {PROVIDERS.map((p) => <SelectItem key={p.value} value={p.value}>{p.label}</SelectItem>)}
            </SelectContent>
          </Select>
        </Field>
        <Field>
          <FieldLabel htmlFor={`${idPrefix}-model`}>Model <RequiredMark /> <InfoTip text="The model's ID at the provider. The assistant needs a model that calls tools." /></FieldLabel>
          <Input id={`${idPrefix}-model`} required value={draft.model} placeholder={MODEL_PLACEHOLDER[draft.provider]} onChange={(e) => set('model')(e.target.value)} />
        </Field>
        {compatible ? (
          <Field>
            <FieldLabel htmlFor={`${idPrefix}-base-url`}>Base URL <RequiredMark /> <InfoTip text={publicOnly ? "The server's OpenAI-compatible API, an https address on the public internet. A local server can be the instance model, in Admin → AI." : "The server's OpenAI-compatible API, such as Ollama's http://localhost:11434/v1."} /></FieldLabel>
            <Input id={`${idPrefix}-base-url`} required type="url" value={draft.base_url} placeholder={publicOnly ? 'https://llm.example.com/v1' : 'http://localhost:11434/v1'} onChange={(e) => set('base_url')(e.target.value)} />
          </Field>
        ) : null}
        <Field>
          <FieldLabel htmlFor={`${idPrefix}-key`}>API key {keptKey || compatible ? null : <RequiredMark />} <InfoTip text="Stored encrypted. Orbit never shows a saved key again." /></FieldLabel>
          <PasswordInput
            id={`${idPrefix}-key`}
            autoComplete="new-password"
            required={!keptKey && !compatible}
            value={draft.api_key}
            placeholder={keyHint}
            onChange={(e) => set('api_key')(e.target.value)}
          />
        </Field>
      </FieldGrid>
      {children}
      <div className="flex flex-wrap items-center justify-between gap-3">
        <p role="status" aria-live="polite" className={test.kind === 'failed' ? 'text-[0.8125rem] text-destructive' : 'text-[0.8125rem] text-muted-foreground'}>
          {test.kind === 'testing' ? 'Testing…' : test.kind === 'passed' || test.kind === 'failed' ? test.text : null}
        </p>
        <div className="flex flex-wrap items-center gap-2">
          {saved.has_key && onRemoveKey ? <Button type="button" variant="ghost" className="text-destructive" onClick={onRemoveKey}>Remove key</Button> : null}
          <Button type="button" variant="outline" disabled={test.kind === 'testing' || !draft.model.trim()} onClick={() => void runTest()}>
            Test connection
          </Button>
          <Button type="submit" disabled={saving}>{saving ? 'Saving…' : submitLabel}</Button>
        </div>
      </div>
    </form>
  )
}
