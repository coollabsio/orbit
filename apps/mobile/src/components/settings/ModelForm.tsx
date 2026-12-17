import { type ReactNode, useState } from 'react'
import { View } from 'react-native'
import { keepsSavedKey } from '@orbit/assistant'

import { type AssistantCapabilities, type AssistantModelBody, connectedText, MODEL_PLACEHOLDER, modelBody, PROVIDERS } from '../../data/assistant-api'
import { errorMessage } from '../../session-context'
import { Button, Input, Text } from '../../ui'
import { FieldLabel, Select } from './Shell'

export type SavedModel = { provider: string; base_url: string; model: string; has_key: boolean; key_hint: string }

type TestState = { kind: 'idle' } | { kind: 'testing' } | { kind: 'passed'; text: string } | { kind: 'failed'; text: string }

/**
 * The web's `ModelForm`: a provider, model and key. The saved key never comes back: the field shows its last
 * characters as a hint, and left empty it keeps the key. Test connection tries the form as it is, with the saved key
 * when the field is empty.
 */
export function ModelForm({
  saved,
  saving,
  submitLabel = 'Save',
  onSave,
  onTest,
  onRemoveKey,
  children,
  publicOnly = false,
}: {
  saved: SavedModel
  saving: boolean
  submitLabel?: string
  onSave: (body: AssistantModelBody) => void
  onTest: (body: AssistantModelBody) => Promise<AssistantCapabilities>
  /** Absent: no Remove key button. */
  onRemoveKey?: () => void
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
  const runTest = async () => {
    setTest({ kind: 'testing' })
    try {
      setTest({ kind: 'passed', text: connectedText(await onTest(modelBody(draft))) })
    } catch (error) {
      setTest({ kind: 'failed', text: errorMessage(error) || 'The connection test failed.' })
    }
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
    <View className="gap-4">
      <View className="gap-2">
        <FieldLabel>Provider</FieldLabel>
        <Select label="Provider" value={draft.provider} options={PROVIDERS} onChange={set('provider')} />
      </View>
      <Input label="Model" required help="The model's ID at the provider. The assistant needs a model that calls tools." autoCapitalize="none" autoCorrect={false} value={draft.model} placeholder={MODEL_PLACEHOLDER[draft.provider]} onChangeText={set('model')} />
      {compatible ? (
        <Input label="Base URL" required help={publicOnly ? "The server's OpenAI-compatible API, an https address on the public internet. A local server can be the instance model, in Admin → AI." : "The server's OpenAI-compatible API, such as Ollama's http://localhost:11434/v1."} autoCapitalize="none" autoCorrect={false} keyboardType="url" value={draft.base_url} placeholder={publicOnly ? 'https://llm.example.com/v1' : 'http://localhost:11434/v1'} onChangeText={set('base_url')} />
      ) : null}
      <Input label="API key" required={!keptKey && !compatible} help="Stored encrypted. Orbit never shows a saved key again." secureTextEntry autoCapitalize="none" autoCorrect={false} textContentType="password" value={draft.api_key} placeholder={keyHint} onChangeText={set('api_key')} />
      {children}
      {test.kind !== 'idle' ? (
        <Text accessibilityLiveRegion="polite" className={`text-[13px] ${test.kind === 'failed' ? 'text-destructive' : 'text-muted-foreground'}`}>
          {test.kind === 'testing' ? 'Testing…' : test.text}
        </Text>
      ) : null}
      <View className="flex-row flex-wrap justify-end gap-2">
        {saved.has_key && onRemoveKey ? <Button label="Remove key" variant="ghost" onPress={onRemoveKey} /> : null}
        <Button label="Test connection" variant="outline" disabled={test.kind === 'testing' || !draft.model.trim()} onPress={() => void runTest()} />
        <Button label={saving ? 'Saving…' : submitLabel} disabled={saving} onPress={() => onSave(modelBody(draft))} />
      </View>
    </View>
  )
}
