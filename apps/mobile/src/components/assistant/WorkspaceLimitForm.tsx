import { useState } from 'react'
import { View } from 'react-native'

import { useSaveWorkspaceLimit } from '../../hooks/assistant'
import { useOrbit } from '../../orbit-context'
import { errorMessage } from '../../session-context'
import { Button, Input } from '../../ui'
import { Note } from '../settings/Shell'

/**
 * An installation admin's monthly limit for one workspace, in place of the instance's; empty uses the instance's.
 * Without `workspaceId` it is the open workspace; `workspaceName` names the workspace in the label (Admin → AI).
 */
export function WorkspaceLimitForm({ workspaceId, workspaceName, saved, onSaved }: { workspaceId?: string; workspaceName?: string; saved: number | null; onSaved?: () => void }) {
  const save = useSaveWorkspaceLimit(workspaceId)
  // the draft belongs to one workspace and the saved value it was edited from: another workspace (the settings stay
  // mounted when the member switches) or a newer saved value starts it again
  const { workspaceId: open } = useOrbit()
  const target = workspaceId ?? open
  const from = `${target}:${saved}`
  const [draft, setDraft] = useState({ from, value: saved === null ? '' : String(saved) })
  const value = draft.from === from ? draft.value : saved === null ? '' : String(saved)
  const setValue = (next: string) => setDraft({ from, value: next })
  const limit = value.trim() === '' ? null : Number(value)
  const valid = limit === null || (Number.isInteger(limit) && limit >= 0)
  return (
    <View className="gap-2">
      <Input
        label={`Monthly limit for ${workspaceName ?? 'this workspace'}`}
        help="Messages a month on the instance model, in place of Messages per workspace each month in Admin → AI. Only installation administrators see this. Leave empty to use the instance limit."
        keyboardType="number-pad"
        placeholder="Instance limit"
        value={value}
        onChangeText={(text) => {
          save.reset()
          setValue(text)
        }}
      />
      {!valid ? <Note error>Enter a whole number, or leave the field empty.</Note> : null}
      {save.isError ? <Note error>{errorMessage(save.error)}</Note> : null}
      {save.isSuccess ? <Note>{limit === null ? 'Using the instance limit.' : 'Limit saved.'}</Note> : null}
      <View className="flex-row justify-end">
        <Button label="Save limit" variant="outline" size="sm" loading={save.isPending} disabled={!valid} onPress={() => save.mutate(limit, { onSuccess: () => onSaved?.() })} />
      </View>
    </View>
  )
}
