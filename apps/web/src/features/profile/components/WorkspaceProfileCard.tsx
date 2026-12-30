import { useState } from 'react'
import { ApiProblem } from '@orbit/api/problem'
import type { WorkspaceProfile, WorkspaceRecord } from '@orbit/api/generated/types.gen'
import { SettingsCard } from '@/components/common/SettingsCard'
import { Button } from '@/components/ui/button'
import { Field, FieldError, FieldLabel } from '@/components/ui/field'
import { Input } from '@/components/ui/input'
import { Label } from '@/components/ui/label'
import { Switch } from '@/components/ui/switch'
import { Textarea } from '@/components/ui/textarea'
import { useCurrentUser } from '@/features/auth/api'
import { useSetWorkspaceProfile, useWorkspaceProfile } from '@/features/profile/api'
import { PROFILE_LIMITS, phoneValid } from '@/features/profile/profileLib'
import { FieldGrid } from '@/features/settings/components/SettingsParts'

type Parts = { title: string; pronouns: string; phone: string; bio: string }

function partsOf(source: Partial<Record<keyof Parts, string | null | undefined>> | null | undefined): Parts {
  return { title: source?.title ?? '', pronouns: source?.pronouns ?? '', phone: source?.phone ?? '', bio: source?.bio ?? '' }
}

function trimmed(parts: Parts): Parts {
  return { title: parts.title.trim(), pronouns: parts.pronouns.trim(), phone: parts.phone.trim(), bio: parts.bio.trim() }
}

/**
 * A separate title, pronouns, phone number and bio for one workspace (#49). While it is on, the people of the
 * workspace see these in place of the account's. A new one starts from the account's details.
 */
export function WorkspaceProfileCard({ workspace }: { workspace: WorkspaceRecord }) {
  const me = useCurrentUser().data
  const profile = useWorkspaceProfile(workspace.id)
  const setProfile = useSetWorkspaceProfile(workspace.id, me?.id ?? '')
  const saved: WorkspaceProfile | undefined = profile.data
  const savedKey = JSON.stringify(saved ?? null)
  const [on, setOn] = useState(false)
  const [form, setForm] = useState<Parts>(partsOf(null))
  const [shownKey, setShownKey] = useState<string | null>(null)
  // the saved workspace profile loaded or changed: the switch and the form follow it
  if (saved && me && shownKey !== savedKey) {
    setShownKey(savedKey)
    setOn(saved.enabled)
    setForm(partsOf(saved.enabled ? saved : me))
  }

  if (!saved || !me) return null
  const next = trimmed(form)
  const dirty = !saved.enabled || JSON.stringify(next) !== JSON.stringify(trimmed(partsOf(saved)))
  const phoneInvalid = next.phone !== '' && !phoneValid(next.phone)
  const set = (part: Partial<Parts>) => setForm((current) => ({ ...current, ...part }))

  const toggle = (checked: boolean) => {
    setProfile.reset()
    if (checked) {
      setForm(partsOf(me))
      setOn(true)
    } else if (saved.enabled) {
      setProfile.mutate(null)
    } else {
      setOn(false)
    }
  }

  const save = (event: React.FormEvent) => {
    event.preventDefault()
    if (!on || !dirty || phoneInvalid || setProfile.isPending) return
    setProfile.mutate(next)
  }

  return (
    <form onSubmit={save}>
      <SettingsCard
        title={`Profile in ${workspace.name}`}
        description="People in this workspace see these details in place of your title, pronouns, phone number and bio. Your name, picture and time zone stay the same in every workspace."
        actions={on ? (
          <Button type="submit" variant="outline" disabled={!dirty || phoneInvalid || setProfile.isPending}>
            {setProfile.isPending ? 'Saving…' : 'Save'}
          </Button>
        ) : null}
      >
        <Label className="flex items-center gap-2">
          <Switch checked={on} disabled={setProfile.isPending} onCheckedChange={toggle} />
          Use a separate profile in this workspace
        </Label>
        {on ? (
          <FieldGrid className="mt-4">
            <Field>
              <FieldLabel htmlFor="workspace-profile-title">Title</FieldLabel>
              <Input id="workspace-profile-title" maxLength={PROFILE_LIMITS.title} value={form.title} onChange={(e) => set({ title: e.target.value })} />
            </Field>
            <Field>
              <FieldLabel htmlFor="workspace-profile-pronouns">Pronouns</FieldLabel>
              <Input id="workspace-profile-pronouns" maxLength={PROFILE_LIMITS.pronouns} value={form.pronouns} onChange={(e) => set({ pronouns: e.target.value })} />
            </Field>
            <Field data-invalid={phoneInvalid || undefined}>
              <FieldLabel htmlFor="workspace-profile-phone">Phone number</FieldLabel>
              <Input
                id="workspace-profile-phone"
                type="tel"
                autoComplete="tel"
                maxLength={PROFILE_LIMITS.phone}
                aria-invalid={phoneInvalid || undefined}
                value={form.phone}
                onChange={(e) => set({ phone: e.target.value })}
              />
              {phoneInvalid ? <FieldError>Use digits, spaces and + - ( ) . only.</FieldError> : null}
            </Field>
            <Field className="min-[900px]:col-span-2">
              <FieldLabel htmlFor="workspace-profile-bio">Bio</FieldLabel>
              <Textarea id="workspace-profile-bio" maxLength={PROFILE_LIMITS.bio} rows={3} value={form.bio} onChange={(e) => set({ bio: e.target.value })} />
            </Field>
          </FieldGrid>
        ) : null}
        {setProfile.isError ? (
          <p className="mt-2 text-xs text-destructive" role="alert">
            {setProfile.error instanceof ApiProblem ? setProfile.error.detail : 'Your workspace profile could not be saved.'}
          </p>
        ) : null}
      </SettingsCard>
    </form>
  )
}
