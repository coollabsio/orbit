import { actionTitle, describeInput, draftIds, mailText } from '@orbit/assistant'
import type { ReactNode } from 'react'
import { View } from 'react-native'

import { useDraftPreviewsReady, useDraftPreview, useFromAddresses } from '../../hooks/mail'
import { Button, Text } from '../../ui'
import { EntityRefView } from './refs'

function Line({ label, children }: { label: string; children: ReactNode }) {
  return (
    <View className="flex-row gap-4">
      <Text className="w-24 text-[12px] leading-[19px] text-muted-foreground">{label}</Text>
      <View className="min-w-0 flex-1 flex-row flex-wrap gap-x-3 gap-y-1">{children}</View>
    </View>
  )
}

const value = 'text-[13px] leading-[19px]'

/** A mail draft as the lines of what its send does: from, to whom, the subject and the start of the text. */
function DraftLines({ id }: { id: string }) {
  const draft = useDraftPreview(id).data
  const from = useFromAddresses(draft?.thread_id ?? undefined).data?.find((a) => a.address_id === draft?.from_address_id)
  if (!draft) {
    return (
      <Line label="Draft">
        <Text className={`${value} text-muted-foreground`}>Loading the draft…</Text>
      </Line>
    )
  }
  const text = mailText(draft.body_html)
  const recipients = (label: string, addresses: string[]) =>
    addresses.length ? (
      <Line label={label}>
        {addresses.map((address) => (
          <Text key={address} className={value}>
            {address}
          </Text>
        ))}
      </Line>
    ) : null
  return (
    <>
      {from ? (
        <Line label="From">
          <Text className={value}>{from.display_name ? `${from.display_name} <${from.address}>` : from.address}</Text>
        </Line>
      ) : null}
      {recipients('To', draft.to)}
      {recipients('Cc', draft.cc)}
      {recipients('Bcc', draft.bcc)}
      <Line label="Subject">
        <Text className={value}>{draft.subject || 'No subject'}</Text>
      </Line>
      {text ? (
        <Line label="Message">
          <Text className={value} numberOfLines={4}>
            {text}
          </Text>
        </Line>
      ) : null}
    </>
  )
}

/** A call's arguments in words, ids as the live entities and a draft as what its send does: what an approval approves. */
export function CallLines({ input }: { input: unknown }) {
  const lines = describeInput(input)
  if (!lines.length) return null
  return (
    <View className="gap-1.5 border-t border-border px-3 py-2">
      {lines.map((line) =>
        line.ref === 'draft' ? (
          <DraftLines key={line.key} id={line.value} />
        ) : (
          <Line key={line.key} label={line.label}>
            {line.ref ? line.value.split(', ').map((id) => <EntityRefView key={id} kind={line.ref!} id={id} />) : <Text className={value}>{line.value}</Text>}
          </Line>
        ),
      )}
    </View>
  )
}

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
  closed = false,
  onAnswer,
}: {
  name: string
  input: unknown
  state: string
  approval: Approval
  /** The run ended without an answer: the approval stays unanswered. */
  closed?: boolean
  onAnswer: (reply: { id: string; approved: boolean }) => void
}) {
  const waiting = state === 'approval-requested' && !closed
  // a mail send is approved on the draft as it is now: Approve waits until it has been read afresh
  const ready = useDraftPreviewsReady(waiting ? draftIds([input]) : [])
  return (
    <View accessibilityLabel={actionTitle(name)} className="min-w-0 rounded-lg border border-primary/40 bg-card">
      <Text className="px-3 pt-2.5 pb-2 font-noto-medium text-[14px]">{actionTitle(name)}</Text>
      <CallLines input={input} />
      <View className="flex-row items-center gap-2 border-t border-border px-3 py-2">
        {waiting ? (
          <>
            <Button label="Approve" size="sm" disabled={!ready} onPress={() => onAnswer({ id: approval.id, approved: true })} />
            <Button label="Deny" size="sm" variant="ghost" onPress={() => onAnswer({ id: approval.id, approved: false })} />
          </>
        ) : (
          <Text className="text-[12px] text-muted-foreground">{state === 'approval-requested' ? 'Not answered' : approval.approved ? 'Approved' : 'Denied'}</Text>
        )}
      </View>
    </View>
  )
}
