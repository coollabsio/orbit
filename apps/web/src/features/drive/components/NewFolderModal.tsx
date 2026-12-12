import { useId, useState } from 'react'
import { Button } from '@/components/ui/button'
import { Input } from '@/components/ui/input'
import { DialogClose, DialogFooter } from '@/components/ui/dialog'
import { Field, FieldLabel } from '@/components/ui/field'
import { Modal } from '@/components/common/Modal'
import { useWorkspace } from '@/features/workspaces/workspaceContext'
import { useCreateFolder } from '../api/items'

/** Create a folder in the open folder (`parentId` null: the drive root). */
export function NewFolderModal({ driveId, parentId, onClose }: { driveId: string; parentId: string | null; onClose: () => void }) {
  const { workspace } = useWorkspace()
  const create = useCreateFolder(workspace.id)
  const [name, setName] = useState('')
  const inputId = useId()

  const submit = async (event: React.FormEvent) => {
    event.preventDefault()
    const trimmed = name.trim()
    if (!trimmed || create.isPending) return
    try {
      await create.mutateAsync({ drive_id: driveId, parent_id: parentId, name: trimmed })
      onClose()
    } catch {
      // Keep the dialog and the draft so the user can retry.
    }
  }

  return (
    <Modal title="New folder" onClose={onClose} className="sm:max-w-md" dismissible={!create.isPending}>
      <form className="grid gap-4" onSubmit={(event) => void submit(event)}>
        <Field>
          <FieldLabel htmlFor={inputId}>Folder name</FieldLabel>
          <Input id={inputId} autoFocus required maxLength={255} value={name} disabled={create.isPending} onChange={(event) => setName(event.target.value)} />
        </Field>
        {create.isError ? <p role="alert" className="text-xs text-destructive">{create.error.message || 'The folder was not created. Try again.'}</p> : null}
        <DialogFooter>
          <DialogClose render={<Button type="button" variant="outline" disabled={create.isPending} />}>Cancel</DialogClose>
          <Button type="submit" disabled={!name.trim() || create.isPending}>
            {create.isPending ? 'Creating…' : 'Create folder'}
          </Button>
        </DialogFooter>
      </form>
    </Modal>
  )
}
