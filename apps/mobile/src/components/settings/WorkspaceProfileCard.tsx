import { useMutation, useQuery, useQueryClient } from '@tanstack/react-query'
import { useState } from 'react'
import { View } from 'react-native'

import { Note, SettingsCard, Toggle } from './Shell'
import { phoneValid, workspaceProfileFormOf, workspaceProfileToSave, type WorkspaceProfileForm } from '../../data/profile'
import { setWorkspaceProfile, workspaceProfile, workspaceProfileKey } from '../../data/workspace-profile-api'
import { useOrbit } from '../../orbit-context'
import { errorMessage } from '../../session-context'
import { Button, Input, Text } from '../../ui'

const LIMITS = { title: 80, pronouns: 40, phone: 32, bio: 500 } as const

/**
 * The web's "Profile in <workspace>" card: a separate title, pronouns, phone number and bio for the current workspace.
 * A new one starts from the account's details.
 */
export function WorkspaceProfileCard() {
  const { client, user, workspace } = useOrbit()
  const queryClient = useQueryClient()
  const key = workspaceProfileKey(workspace.id)
  const saved = useQuery({ queryKey: key, queryFn: () => workspaceProfile(client, workspace.id) }).data
  const change = useMutation({
    mutationFn: (body: WorkspaceProfileForm | null) => setWorkspaceProfile(client, workspace.id, body),
    onSuccess: (profile) => queryClient.setQueryData(key, profile),
  })
  const savedKey = JSON.stringify(saved ?? null)
  const [on, setOn] = useState(false)
  const [form, setForm] = useState<WorkspaceProfileForm>(workspaceProfileFormOf({}))
  const [shownKey, setShownKey] = useState<string | null>(null)
  // the saved workspace profile loaded or changed: the switch and the form follow it
  if (saved && shownKey !== savedKey) {
    setShownKey(savedKey)
    setOn(saved.enabled)
    setForm(workspaceProfileFormOf(saved.enabled ? saved : user))
  }
  if (!saved) return null

  const toSave = workspaceProfileToSave(saved, form)
  const phoneInvalid = form.phone.trim() !== '' && !phoneValid(form.phone.trim())
  const set = (part: Partial<WorkspaceProfileForm>) => setForm((current) => ({ ...current, ...part }))
  const toggle = (checked: boolean) => {
    change.reset()
    if (checked) {
      setForm(workspaceProfileFormOf(user))
      setOn(true)
    } else if (saved.enabled) {
      change.mutate(null)
    } else {
      setOn(false)
    }
  }

  return (
    <SettingsCard
      title={`Profile in ${workspace.name}`}
      description="People in this workspace see these details in place of your title, pronouns, phone number and bio. Your name, picture and time zone stay the same in every workspace."
    >
      <View className="flex-row items-center gap-2">
        <Toggle label="Use a separate profile in this workspace" value={on} disabled={change.isPending} onChange={toggle} />
        <View className="flex-1">
          <Text className="text-[13px] leading-[18px] text-foreground">Use a separate profile in this workspace</Text>
        </View>
      </View>
      {on ? (
        <View className="mt-4 gap-4">
          <Input label="Title" value={form.title} onChangeText={(title) => set({ title })} maxLength={LIMITS.title} />
          <Input label="Pronouns" value={form.pronouns} onChangeText={(pronouns) => set({ pronouns })} maxLength={LIMITS.pronouns} />
          <Input
            label="Phone number"
            value={form.phone}
            onChangeText={(phone) => set({ phone })}
            keyboardType="phone-pad"
            autoComplete="tel"
            maxLength={LIMITS.phone}
            error={phoneInvalid ? 'Use digits, spaces and + - ( ) . only.' : undefined}
          />
          <Input label="Bio" value={form.bio} onChangeText={(bio) => set({ bio })} multiline maxLength={LIMITS.bio} />
        </View>
      ) : null}
      {change.isError ? <View className="mt-3"><Note error>{errorMessage(change.error)}</Note></View> : null}
      {on && toSave ? (
        <View className="mt-4 flex-row justify-end">
          <Button label="Save" loading={change.isPending} disabled={phoneInvalid} onPress={() => change.mutate(toSave)} />
        </View>
      ) : null}
    </SettingsCard>
  )
}
