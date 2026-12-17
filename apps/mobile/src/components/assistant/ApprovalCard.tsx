import { actionTitle, describeInput } from '@orbit/assistant'
import { View } from 'react-native'

import { Button, Text } from '../../ui'
import { EntityRefView } from './refs'

type Approval = { id: string; approved?: boolean; reason?: string }

/**
 * A risky call that waits for the person: what it will do, its arguments in words (ids as the live entities), and
 * Approve or Deny. The answer keeps the action's name ("Approved", "Denied").
 */
export function ApprovalCard({ name, input, state, approval, onAnswer }: { name: string; input: unknown; state: string; approval: Approval; onAnswer: (reply: { id: string; approved: boolean }) => void }) {
  const lines = describeInput(input)
  const waiting = state === 'approval-requested'
  return (
    <View accessibilityLabel={actionTitle(name)} className="min-w-0 rounded-lg border border-primary/40 bg-card">
      <Text className="px-3 pt-2.5 pb-2 font-noto-medium text-[14px]">{actionTitle(name)}</Text>
      {lines.length ? (
        <View className="gap-1.5 border-t border-border px-3 py-2">
          {lines.map((line) => (
            <View key={line.key} className="flex-row gap-4">
              <Text className="w-24 text-[12px] leading-[19px] text-muted-foreground">{line.label}</Text>
              <View className="min-w-0 flex-1 flex-row flex-wrap gap-x-3 gap-y-1">
                {line.ref ? line.value.split(', ').map((id) => <EntityRefView key={id} kind={line.ref!} id={id} />) : <Text className="text-[13px] leading-[19px]">{line.value}</Text>}
              </View>
            </View>
          ))}
        </View>
      ) : null}
      <View className="flex-row items-center gap-2 border-t border-border px-3 py-2">
        {waiting ? (
          <>
            <Button label="Approve" size="sm" onPress={() => onAnswer({ id: approval.id, approved: true })} />
            <Button label="Deny" size="sm" variant="ghost" onPress={() => onAnswer({ id: approval.id, approved: false })} />
          </>
        ) : (
          <Text className="text-[12px] text-muted-foreground">{approval.approved ? 'Approved' : 'Denied'}</Text>
        )}
      </View>
    </View>
  )
}
