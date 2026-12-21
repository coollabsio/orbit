import type { ReactNode } from 'react'
import { actionTitle, describeInput, draftIds, mailText } from '@orbit/assistant'
import type { ChatAddToolApproveResponseFunction } from 'ai'
import { Button } from '@/components/ui/button'
import { useDraftPreview, useDraftPreviewsReady, useFromAddresses } from '@/features/mail/api/queries'
import { EntityRefView } from './refs'

function Line({ label, children }: { label: string; children: ReactNode }) {
  return (
    <div className="contents">
      <dt className="text-muted-foreground">{label}</dt>
      <dd className="flex min-w-0 flex-wrap gap-x-3 gap-y-1 break-words">{children}</dd>
    </div>
  )
}

/** A mail draft as the lines of what its send does: from, to whom, the subject and the start of the text. */
function DraftLines({ id }: { id: string }) {
  const draft = useDraftPreview(id).data
  const from = useFromAddresses(draft?.thread_id ?? undefined).data?.find((a) => a.address_id === draft?.from_address_id)
  if (!draft) {
    return (
      <Line label="Draft">
        <span className="text-muted-foreground">Loading the draft…</span>
      </Line>
    )
  }
  const text = mailText(draft.body_html)
  const recipients = (label: string, addresses: string[]) =>
    addresses.length ? (
      <Line label={label}>
        {addresses.map((address) => (
          <span key={address}>{address}</span>
        ))}
      </Line>
    ) : null
  return (
    <>
      {from ? <Line label="From">{from.display_name ? `${from.display_name} <${from.address}>` : from.address}</Line> : null}
      {recipients('To', draft.to)}
      {recipients('Cc', draft.cc)}
      {recipients('Bcc', draft.bcc)}
      <Line label="Subject">{draft.subject || 'No subject'}</Line>
      {text ? (
        <Line label="Message">
          <span className="line-clamp-4">{text}</span>
        </Line>
      ) : null}
    </>
  )
}

type Approval = { id: string; approved?: boolean; reason?: string }

/** A call's arguments in words, ids as the live entities: what an approval approves. */
export function CallLines({ input }: { input: unknown }) {
  const lines = describeInput(input)
  if (!lines.length) return null
  return (
    <dl className="grid grid-cols-[auto_minmax(0,1fr)] gap-x-4 gap-y-1.5 border-t border-border px-3 py-2 text-xs">
      {lines.map((line) =>
        line.ref === 'draft' ? (
          <DraftLines key={line.key} id={line.value} />
        ) : (
          <Line key={line.key} label={line.label}>
            {line.ref ? line.value.split(', ').map((id) => <EntityRefView key={id} kind={line.ref!} id={id} />) : line.value}
          </Line>
        ),
      )}
    </dl>
  )
}

/**
 * A risky call that waits for the person: what it will do, its arguments in words (ids as the live entities), and
 * Approve or Deny. The answer keeps the action's name ("Approved", "Denied").
 */
export function ApprovalCard({
  name,
  input,
  state,
  approval,
  closed = false,
  addToolApprovalResponse,
}: {
  name: string
  input: unknown
  state: string
  approval: Approval
  /** The run ended without an answer: the approval stays unanswered. */
  closed?: boolean
  addToolApprovalResponse: ChatAddToolApproveResponseFunction
}) {
  const waiting = state === 'approval-requested' && !closed
  // a mail send is approved on the draft as it is now: Approve waits until it has been read afresh
  const ready = useDraftPreviewsReady(waiting ? draftIds([input]) : [])
  return (
    <section data-assistant-card aria-label={actionTitle(name)} className="min-w-0 rounded-lg border border-primary/40 bg-card text-[13px]">
      <header className="px-3 pt-2.5 pb-2 font-medium">{actionTitle(name)}</header>
      <CallLines input={input} />
      <footer className="flex items-center gap-2 border-t border-border px-3 py-2">
        {waiting ? (
          <>
            <Button size="sm" disabled={!ready} onClick={() => addToolApprovalResponse({ id: approval.id, approved: true })}>
              Approve
            </Button>
            <Button size="sm" variant="ghost" onClick={() => addToolApprovalResponse({ id: approval.id, approved: false })}>
              Deny
            </Button>
          </>
        ) : (
          <span className="text-xs text-muted-foreground">{state === 'approval-requested' ? 'Not answered' : approval.approved ? 'Approved' : 'Denied'}</span>
        )}
      </footer>
    </section>
  )
}
