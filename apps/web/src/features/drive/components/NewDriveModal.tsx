import { useId, useState } from 'react'
import { useNavigate } from 'react-router'
import { Button } from '@/components/ui/button'
import { Input } from '@/components/ui/input'
import { DialogClose, DialogFooter } from '@/components/ui/dialog'
import { Field, FieldLabel } from '@/components/ui/field'
import { Modal } from '@/components/common/Modal'
import { InfoTip } from '@/components/common/InfoTip'
import { useWorkspace } from '@/features/workspaces/workspaceContext'
import { useCreateDrive } from '../api/drives'

/** Create a shared drive; the creator becomes its manager. */
export function NewDriveModal({ onClose }: { onClose: () => void }) {
  const { workspace } = useWorkspace()
  const navigate = useNavigate()
  const create = useCreateDrive(workspace.id)
  const [name, setName] = useState('')
  const inputId = useId()

  const submit = async (event: React.FormEvent) => {
    event.preventDefault()
    const trimmed = name.trim()
    if (!trimmed || create.isPending) return
    try {
      const drive = await create.mutateAsync({ name: trimmed })
      onClose()
      navigate(`/drive/${drive.id}`)
    } catch {
      // Keep the dialog and the draft so the user can retry.
    }
  }

  return (
    <Modal title="New shared drive" onClose={onClose} className="sm:max-w-md" dismissible={!create.isPending}>
      <form className="grid gap-4" onSubmit={(event) => void submit(event)}>
        <Field>
          <FieldLabel htmlFor={inputId}>
            Drive name <InfoTip text="A shared drive belongs to the workspace. Its members open every file in it, and you manage who they are." />
          </FieldLabel>
          <Input id={inputId} autoFocus required value={name} disabled={create.isPending} onChange={(event) => setName(event.target.value)} />
        </Field>
        {create.isError ? <p role="alert" className="text-xs text-destructive">The drive was not created. Try again.</p> : null}
        <DialogFooter>
          <DialogClose render={<Button type="button" variant="outline" disabled={create.isPending} />}>Cancel</DialogClose>
          <Button type="submit" disabled={!name.trim() || create.isPending}>
            {create.isPending ? 'Creating…' : 'Create drive'}
          </Button>
        </DialogFooter>
      </form>
    </Modal>
  )
}
