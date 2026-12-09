import { router } from 'expo-router'
import { useState } from 'react'
import { View } from 'react-native'

import { AdminShell, Note, SettingsCard, SettingsRow } from '../../../../components/settings/Shell'
import { alertRoute, alertTitle } from '../../../../data/admin-api'
import { useAdminAlerts, useDismissAdminAlert } from '../../../../hooks/admin'
import { errorMessage } from '../../../../session-context'
import { Button, Text } from '../../../../ui'

/**
 * The web's Admin → Alerts: the instance problems that need an admin (a failed mail certificate renewal, a certificate
 * that expires soon, a Cloudflare TXT record Orbit could not delete, a failed scheduled backup). Open takes the admin to
 * the screen that fixes it; Dismiss ends the alert now.
 */
export default function AdminAlertsScreen() {
  const alerts = useAdminAlerts()
  const dismiss = useDismissAdminAlert()
  const [notice, setNotice] = useState<{ text: string; error: boolean } | null>(null)
  const list = alerts.data ?? []
  return (
    <AdminShell onRefresh={() => alerts.refetch()}>
      <SettingsCard
        title="Alerts"
        description="Orbit opens an alert when something needs an admin. An alert ends by itself when the problem ends. When System email is set, admins also get an email when a certificate renewal or a backup fails."
        flush
      >
        {notice ? (
          <View accessibilityLiveRegion="polite" className="border-b border-border px-4 py-2">
            <Note error={notice.error}>{notice.text}</Note>
          </View>
        ) : null}
        {alerts.isPending ? <View className="p-4"><Note loading>Loading alerts…</Note></View> : null}
        {alerts.isError ? (
          <View className="p-4 flex-row items-center gap-2">
            <Note error>Alerts could not be loaded.</Note>
            <Button label="Retry" variant="ghost" onPress={() => void alerts.refetch()} />
          </View>
        ) : null}
        {alerts.data && list.length === 0 ? <View className="p-4"><Note>No open alerts.</Note></View> : null}
        {list.map((alert, index) => {
          const route = alertRoute(alert.link)
          const title = alertTitle(alert.kind)
          const dismissing = dismiss.isPending && dismiss.variables === alert.kind
          return (
            <SettingsRow key={alert.kind} first={index === 0}>
              <View className="flex-1 min-w-0 gap-1">
                <Text className="font-noto-medium text-[13px] leading-[19.5px] text-foreground">{title}</Text>
                <Text className="text-[13px] leading-[19px] text-muted-foreground">{alert.message}</Text>
                <Text className="text-[12px] leading-[16px] text-muted-foreground/70">
                  {`Since ${new Date(alert.created_at).toLocaleString()} · Last seen ${new Date(alert.updated_at).toLocaleString()}`}
                </Text>
                <View className="mt-1 flex-row flex-wrap gap-1.5">
                  {route ? <Button label="Open" icon="arrowRight" size="sm" variant="outline" onPress={() => router.push(route)} /> : null}
                  <Button
                    label={dismissing ? 'Dismissing…' : 'Dismiss'}
                    size="sm"
                    variant="ghost"
                    disabled={dismissing}
                    onPress={() => {
                      setNotice(null)
                      dismiss.mutate(alert.kind, {
                        onSuccess: () => setNotice({ text: `${title}: dismissed.`, error: false }),
                        onError: (error) => setNotice({ text: `The alert could not be dismissed. ${errorMessage(error)}`, error: true }),
                      })
                    }}
                  />
                </View>
              </View>
            </SettingsRow>
          )
        })}
      </SettingsCard>
    </AdminShell>
  )
}
