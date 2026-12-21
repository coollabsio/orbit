import { useState, type FormEvent } from 'react'
import { Edit as Pencil, MagicStar, Trash } from 'reicon-react'
import { toast } from 'sonner'
import type { AssistantMemory } from '@orbit/api/generated/types.gen'
import { confirmAction } from '@/components/common/confirmAction'
import { EmptyState } from '@/components/common/EmptyState'
import { InfoTip } from '@/components/common/InfoTip'
import { SettingsCard } from '@/components/common/SettingsCard'
import { Button } from '@/components/ui/button'
import { Input } from '@/components/ui/input'
import { LoadingText } from '@/components/ui/spinner'
import { Switch } from '@/components/ui/switch'
import { Automations } from '@/features/assistant/Automations'
import { problemText } from '@/features/assistant/ModelForm'
import { useAssistantMemories, useAssistantPreferences, useMemoryWrites, useSaveAssistantPreferences } from '@/features/assistant/settingsApi'
import { SettingsRow } from '@/features/settings/components/SettingsParts'
import { useWorkspace } from '@/features/workspaces/workspaceContext'
import { shortDate } from '@/lib/format'

/** The server's limit on one memory. */
const MAX_MEMORY = 300

/** Account → Assistant: the member's memory switch, the facts the assistant keeps about them in this workspace, and
 *  their automations. */
export function AssistantAccountPage() {
  const { workspace } = useWorkspace()
  return (
    <>
      <MemorySwitch workspaceId={workspace.id} />
      <Memories workspaceId={workspace.id} />
      <Automations workspaceId={workspace.id} />
    </>
  )
}

function MemorySwitch({ workspaceId }: { workspaceId: string }) {
  const preferences = useAssistantPreferences(workspaceId)
  const save = useSaveAssistantPreferences(workspaceId)
  const on = save.isPending ? save.variables.memory_enabled : (preferences.data?.memory_enabled ?? true)
  return (
    <SettingsCard title="Assistant" description="Your own assistant settings in this workspace. Only you see them.">
      <div className="flex items-center justify-between gap-4">
        <span id="assistant-memory-label" className="flex items-center gap-1.5 text-sm font-medium">
          Use memory
          <InfoTip text="The assistant saves lasting facts about you, such as how you like answers, and reads them in every conversation. When off, it neither reads nor saves memories." />
        </span>
        <Switch
          aria-labelledby="assistant-memory-label"
          checked={on}
          disabled={preferences.isPending}
          onCheckedChange={(memory_enabled: boolean) =>
            save.mutate({ memory_enabled }, { onError: (error) => toast.error(problemText(error, 'The setting could not be saved.')) })
          }
        />
      </div>
    </SettingsCard>
  )
}

function Memories({ workspaceId }: { workspaceId: string }) {
  const memories = useAssistantMemories(workspaceId)
  const writes = useMemoryWrites(workspaceId)
  const [editing, setEditing] = useState<string | null>(null)
  const list = memories.data?.memories ?? []
  const limit = memories.data?.limit ?? 50

  async function clearAll() {
    const confirmed = await confirmAction({
      title: 'Clear all memories?',
      description: `The assistant forgets all ${list.length} facts it keeps about you in this workspace. This cannot be undone.`,
      confirmLabel: 'Clear all',
      danger: true,
    })
    if (confirmed) writes.clear.mutate(undefined, { onError: (error) => toast.error(problemText(error, 'The memories could not be cleared.')) })
  }

  return (
    <SettingsCard
      title="Memories"
      description="What the assistant knows about you. It saves a fact when you ask it to remember something, or when it learns a lasting preference."
      flush
      actions={memories.data ? (
        <>
          <span className="text-xs text-muted-foreground tabular-nums">{list.length} of {limit}</span>
          {list.length > 0 ? <Button type="button" variant="ghost" size="sm" disabled={writes.clear.isPending} onClick={() => void clearAll()}>Clear all</Button> : null}
        </>
      ) : null}
    >
      <div className="flex flex-col divide-y">
        {memories.isPending ? <SettingsRow><LoadingText>Loading memories…</LoadingText></SettingsRow> : null}
        {memories.isError ? <SettingsRow role="alert">Memories could not be loaded. <Button variant="ghost" onClick={() => void memories.refetch()}>Retry</Button></SettingsRow> : null}
        {memories.data && list.length === 0 ? (
          <EmptyState size="sm" icon={MagicStar} title="No memories yet" description="Tell the assistant to remember something, or add a fact below." />
        ) : null}
        {list.map((memory) =>
          editing === memory.id ? (
            <EditRow key={memory.id} memory={memory} pending={writes.edit.isPending} onCancel={() => setEditing(null)} onSave={(content) =>
              writes.edit.mutate({ id: memory.id, content }, {
                onSuccess: () => setEditing(null),
                onError: (error) => toast.error(problemText(error, 'The memory could not be saved.')),
              })}
            />
          ) : (
            <SettingsRow key={memory.id} className="flex-nowrap items-start">
              <div className="flex min-w-0 flex-1 flex-col gap-0.5">
                <span className="text-[0.8125rem] break-words text-foreground">{memory.content}</span>
                <span className="text-xs text-muted-foreground/70">
                  {memory.source === 'assistant' ? 'Saved by the assistant' : 'Written by you'} on {shortDate(new Date(memory.updated_at).toISOString())}
                </span>
              </div>
              <Button type="button" variant="ghost" size="icon-sm" aria-label={`Edit memory: ${memory.content}`} onClick={() => setEditing(memory.id)}>
                <Pencil />
              </Button>
              <Button type="button" variant="ghost" size="icon-sm" aria-label={`Delete memory: ${memory.content}`} disabled={writes.remove.isPending} onClick={() =>
                writes.remove.mutate(memory.id, { onError: (error) => toast.error(problemText(error, 'The memory could not be deleted.')) })}
              >
                <Trash />
              </Button>
            </SettingsRow>
          ),
        )}
        {memories.data ? <AddRow full={list.length >= limit} pending={writes.add.isPending} onAdd={(content, done) =>
          writes.add.mutate(content, { onSuccess: done, onError: (error) => toast.error(problemText(error, 'The memory could not be added.')) })}
        /> : null}
      </div>
    </SettingsCard>
  )
}

function EditRow({ memory, pending, onSave, onCancel }: { memory: AssistantMemory; pending: boolean; onSave: (content: string) => void; onCancel: () => void }) {
  const [content, setContent] = useState(memory.content)
  const text = content.trim()
  function submit(event: FormEvent) {
    event.preventDefault()
    if (text && text !== memory.content) onSave(text)
    else if (text === memory.content) onCancel()
  }
  return (
    <form className="flex items-center gap-2 px-4 py-3" onSubmit={submit}>
      <Input aria-label="Memory" autoFocus value={content} maxLength={MAX_MEMORY} onChange={(event) => setContent(event.target.value)} onKeyDown={(event) => {
        if (event.key === 'Escape') onCancel()
      }} />
      <Button type="submit" size="sm" disabled={!text || pending}>Save</Button>
      <Button type="button" variant="ghost" size="sm" onClick={onCancel}>Cancel</Button>
    </form>
  )
}

function AddRow({ full, pending, onAdd }: { full: boolean; pending: boolean; onAdd: (content: string, done: () => void) => void }) {
  const [content, setContent] = useState('')
  const text = content.trim()
  return (
    <form className="flex items-center gap-2 px-4 py-3" onSubmit={(event) => {
      event.preventDefault()
      if (text) onAdd(text, () => setContent(''))
    }}>
      <Input aria-label="New memory" placeholder={full ? 'Memory is full. Delete a memory to add one.' : 'Add a fact, such as “I work in Berlin”'} disabled={full} value={content} maxLength={MAX_MEMORY} onChange={(event) => setContent(event.target.value)} />
      <Button type="submit" size="sm" variant="outline" disabled={full || !text || pending}>Add</Button>
    </form>
  )
}
