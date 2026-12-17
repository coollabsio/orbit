import { actionTitle, describeInput } from '@orbit/assistant'
import type { ChatAddToolApproveResponseFunction } from 'ai'
import { Button } from '@/components/ui/button'
import { EntityRefView } from './refs'

type Approval = { id: string; approved?: boolean; reason?: string }

/**
 * A risky call that waits for the person: what it will do, its arguments in words (ids as the live entities), and
 * Approve or Deny. The answer keeps the action's name ("Approved", "Denied").
 */
export function ApprovalCard({
  name,
  input,
  state,
  approval,
  addToolApprovalResponse,
}: {
  name: string
  input: unknown
  state: string
  approval: Approval
  addToolApprovalResponse: ChatAddToolApproveResponseFunction
}) {
  const lines = describeInput(input)
  const waiting = state === 'approval-requested'
  return (
    <section data-assistant-card aria-label={actionTitle(name)} className="min-w-0 rounded-lg border border-primary/40 bg-card text-[13px]">
      <header className="px-3 pt-2.5 pb-2 font-medium">{actionTitle(name)}</header>
      {lines.length ? (
        <dl className="grid grid-cols-[auto_minmax(0,1fr)] gap-x-4 gap-y-1.5 border-t border-border px-3 py-2 text-xs">
          {lines.map((line) => (
            <div key={line.key} className="contents">
              <dt className="text-muted-foreground">{line.label}</dt>
              <dd className="flex min-w-0 flex-wrap gap-x-3 gap-y-1 break-words">
                {line.ref
                  ? line.value.split(', ').map((id) => <EntityRefView key={id} kind={line.ref!} id={id} />)
                  : line.value}
              </dd>
            </div>
          ))}
        </dl>
      ) : null}
      <footer className="flex items-center gap-2 border-t border-border px-3 py-2">
        {waiting ? (
          <>
            <Button size="sm" onClick={() => addToolApprovalResponse({ id: approval.id, approved: true })}>
              Approve
            </Button>
            <Button size="sm" variant="ghost" onClick={() => addToolApprovalResponse({ id: approval.id, approved: false })}>
              Deny
            </Button>
          </>
        ) : (
          <span className="text-xs text-muted-foreground">{approval.approved ? 'Approved' : 'Denied'}</span>
        )}
      </footer>
    </section>
  )
}
