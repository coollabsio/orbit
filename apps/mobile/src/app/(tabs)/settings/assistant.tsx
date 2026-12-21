import { useState } from 'react'
import { Alert, View } from 'react-native'

import { Automations } from '../../../components/assistant/Automations'
import { ACCOUNT_NAV, Note, OptionText, SettingsCard, SettingsRow, SettingsShell, Toggle } from '../../../components/settings/Shell'
import { type AssistantMemory, memorySource } from '../../../data/assistant-api'
import { relativeTime } from '../../../data/format'
import { useAssistantPreferences, useAutomations, useMemories, useMemoryWrites, useSaveAssistantPreferences } from '../../../hooks/assistant'
import { errorMessage } from '../../../session-context'
import { Button, IconButton, Input, Text } from '../../../ui'

/** The server's limit on one memory. */
const MAX_MEMORY = 300

const failed = (title: string) => (error: Error) => Alert.alert(title, errorMessage(error))

/** The web's Account → Assistant: the member's memory switch, the facts the assistant keeps about them here, and the
 *  automations it runs for them. */
export default function AssistantAccountScreen() {
  const memories = useMemories()
  const preferences = useAssistantPreferences()
  const automations = useAutomations()
  return (
    <SettingsShell title="Account settings" nav={ACCOUNT_NAV} onRefresh={() => Promise.all([memories.refetch(), preferences.refetch(), automations.refetch()])}>
      <MemorySwitch />
      <Memories />
      <Automations />
    </SettingsShell>
  )
}

function MemorySwitch() {
  const preferences = useAssistantPreferences()
  const save = useSaveAssistantPreferences()
  const on = save.isPending ? save.variables.memory_enabled : (preferences.data?.memory_enabled ?? true)
  return (
    <SettingsCard title="Assistant" description="Your own assistant settings in this workspace. Only you see them." flush>
      <SettingsRow first>
        <OptionText title="Use memory" help="The assistant saves lasting facts about you, such as how you like answers, and reads them in every conversation. When off, it neither reads nor saves memories." />
        <Toggle label="Use memory" value={on} disabled={preferences.isPending} onChange={(memory_enabled) => save.mutate({ memory_enabled }, { onError: failed('The setting could not be saved.') })} />
      </SettingsRow>
    </SettingsCard>
  )
}

function Memories() {
  const memories = useMemories()
  const writes = useMemoryWrites()
  const [editing, setEditing] = useState<string | null>(null)
  const list = memories.data?.memories ?? []
  const limit = memories.data?.limit ?? 50

  const clearAll = () =>
    Alert.alert('Clear all memories?', `The assistant forgets all ${list.length} facts it keeps about you in this workspace. This cannot be undone.`, [
      { text: 'Cancel', style: 'cancel' },
      { text: 'Clear all', style: 'destructive', onPress: () => writes.clear.mutate(undefined, { onError: failed('The memories could not be cleared.') }) },
    ])

  return (
    <SettingsCard
      title="Memories"
      description="What the assistant knows about you. It saves a fact when you ask it to remember something, or when it learns a lasting preference."
      flush
      actions={memories.data ? (
        <View className="flex-row items-center gap-2">
          <Text className="text-[12px] text-muted-foreground">{list.length} of {limit}</Text>
          {list.length > 0 ? <Button label="Clear all" variant="ghost" size="sm" disabled={writes.clear.isPending} onPress={clearAll} /> : null}
        </View>
      ) : undefined}
    >
      {memories.isPending ? <View className="p-4"><Note loading>Loading memories…</Note></View> : null}
      {memories.isError ? <View className="p-4"><Note error>Memories could not be loaded.</Note></View> : null}
      {memories.isSuccess && list.length === 0 ? <View className="p-4"><Note>No memories yet. Tell the assistant to remember something, or add a fact below.</Note></View> : null}
      {list.map((memory, index) =>
        editing === memory.id ? (
          <EditRow key={memory.id} first={index === 0} memory={memory} pending={writes.edit.isPending} onCancel={() => setEditing(null)} onSave={(content) =>
            writes.edit.mutate({ id: memory.id, content }, { onSuccess: () => setEditing(null), onError: failed('The memory could not be saved.') })}
          />
        ) : (
          <SettingsRow key={memory.id} first={index === 0}>
            <View className="flex-1 min-w-0 gap-0.5">
              <Text className="text-[13px] leading-[19.5px] text-foreground">{memory.content}</Text>
              <Text className="text-[12px] leading-[16px] text-muted-foreground/70">{memorySource(memory)} {relativeTime(new Date(memory.updated_at).toISOString())}</Text>
            </View>
            <IconButton icon="edit" label={`Edit memory: ${memory.content}`} onPress={() => setEditing(memory.id)} />
            <IconButton icon="trash" label={`Delete memory: ${memory.content}`} disabled={writes.remove.isPending} onPress={() => writes.remove.mutate(memory.id, { onError: failed('The memory could not be deleted.') })} />
          </SettingsRow>
        ),
      )}
      {memories.isSuccess ? <AddRow first={list.length === 0} full={list.length >= limit} pending={writes.add.isPending} onAdd={(content, done) =>
        writes.add.mutate(content, { onSuccess: done, onError: failed('The memory could not be added.') })}
      /> : null}
    </SettingsCard>
  )
}

function EditRow({ memory, first, pending, onSave, onCancel }: { memory: AssistantMemory; first: boolean; pending: boolean; onSave: (content: string) => void; onCancel: () => void }) {
  const [content, setContent] = useState(memory.content)
  const text = content.trim()
  const submit = () => (text === memory.content ? onCancel() : text ? onSave(text) : undefined)
  return (
    <SettingsRow first={first}>
      <View className="flex-1 min-w-0 gap-2">
        <Input accessibilityLabel="Memory" autoFocus value={content} maxLength={MAX_MEMORY} onChangeText={setContent} onSubmitEditing={submit} returnKeyType="done" />
        <View className="flex-row justify-end gap-2">
          <Button label="Cancel" variant="ghost" size="sm" onPress={onCancel} />
          <Button label="Save" size="sm" loading={pending} disabled={!text} onPress={submit} />
        </View>
      </View>
    </SettingsRow>
  )
}

function AddRow({ first, full, pending, onAdd }: { first: boolean; full: boolean; pending: boolean; onAdd: (content: string, done: () => void) => void }) {
  const [content, setContent] = useState('')
  const text = content.trim()
  const submit = () => (text ? onAdd(text, () => setContent('')) : undefined)
  return (
    <SettingsRow first={first}>
      <View className="flex-1 min-w-0">
        <Input
          accessibilityLabel="New memory"
          placeholder={full ? 'Memory is full. Delete a memory to add one.' : 'Add a fact, such as “I work in Berlin”'}
          editable={!full}
          value={content}
          maxLength={MAX_MEMORY}
          onChangeText={setContent}
          onSubmitEditing={submit}
          returnKeyType="done"
        />
      </View>
      <Button label="Add" variant="outline" size="sm" loading={pending} disabled={full || !text} onPress={submit} />
    </SettingsRow>
  )
}
