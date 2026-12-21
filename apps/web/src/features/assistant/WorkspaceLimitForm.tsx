import { useState, type FormEvent } from 'react'
import { toast } from 'sonner'
import { InfoTip } from '@/components/common/InfoTip'
import { Button } from '@/components/ui/button'
import { Input } from '@/components/ui/input'
import { problemText } from '@/features/assistant/ModelForm'
import { useSaveWorkspaceLimit } from '@/features/assistant/settingsApi'

/**
 * An installation admin's monthly limit for one workspace, in place of the instance's; empty uses the instance's.
 * `workspaceName` names the workspace in the label (Admin → AI); without it the label says "this workspace".
 */
export function WorkspaceLimitForm({ workspaceId, workspaceName, saved, onSaved }: { workspaceId: string; workspaceName?: string; saved: number | null; onSaved?: () => void }) {
  const save = useSaveWorkspaceLimit(workspaceId)
  // the draft belongs to one workspace and the saved value it was edited from: another workspace (the settings stay
  // mounted when the member switches) or a newer saved value starts it again
  const from = `${workspaceId}:${saved}`
  const [draft, setDraft] = useState({ from, value: saved === null ? '' : String(saved) })
  const value = draft.from === from ? draft.value : saved === null ? '' : String(saved)
  const setValue = (next: string) => setDraft({ from, value: next })
  const limit = value.trim() === '' ? null : Number(value)
  const valid = limit === null || (Number.isInteger(limit) && limit >= 0)
  const inputId = `assistant-workspace-limit-${workspaceId}`
  function submit(event: FormEvent) {
    event.preventDefault()
    if (!valid) return
    save.mutate(limit, {
      onSuccess: () => {
        toast(limit === null ? 'Using the instance limit' : 'Limit saved')
        onSaved?.()
      },
      onError: (error) => toast.error(problemText(error, 'The limit could not be saved.')),
    })
  }
  return (
    <form className="flex flex-wrap items-end gap-2" onSubmit={submit}>
      <label className="flex min-w-0 flex-col gap-1.5 text-[0.8125rem] font-medium" htmlFor={inputId}>
        <span className="inline-flex items-center gap-1.5">
          Monthly limit for {workspaceName ?? 'this workspace'} <InfoTip text="Messages a month on the instance model, in place of Messages per workspace each month in Admin → AI. Only installation administrators see this. Leave empty to use the instance limit." />
        </span>
        <Input id={inputId} inputMode="numeric" className="w-40" placeholder="Instance limit" value={value} aria-invalid={!valid} onChange={(event) => setValue(event.target.value)} />
      </label>
      <Button type="submit" variant="outline" size="sm" disabled={!valid || save.isPending}>Save limit</Button>
    </form>
  )
}
