import type { ApiTokenRecord } from '@orbit/api/generated/types.gen'
import * as Clipboard from 'expo-clipboard'
import { useState } from 'react'
import { View } from 'react-native'

import { McpCards, ConnectedApps } from '../../../components/settings/Agentic'
import { CreateTokenDialog } from '../../../components/settings/CreateTokenDialog'
import { ConfirmDialog, type ConfirmRequest } from '../../../components/settings/Dialog'
import { Badge, RowIcon, SettingsCard, SettingsRow, SettingsShell, WORKSPACE_NAV } from '../../../components/settings/Shell'
import { relativeTime, shortDate } from '../../../data/format'
import { isExpired, tokenSummary } from '../../../data/workspace-settings-api'
import { useOAuthConnections } from '../../../hooks/account'
import { useApiTokens, useApiTokenWrites } from '../../../hooks/workspace-settings'
import { useOrbit } from '../../../orbit-context'
import { useProjects } from '../../../queries'
import { Button, Text } from '../../../ui'

/** Workspace settings → API & MCP: the MCP address, client setup, this workspace's API tokens and the connected apps. */
export default function ApiMcpScreen() {
  const { workspace } = useOrbit()
  const canManage = workspace.permissions.includes('api_tokens.manage')
  const canCreate = canManage || workspace.permissions.includes('workspace.export_personal')
  const tokens = useApiTokens(canCreate)
  const connections = useOAuthConnections()
  return (
    <SettingsShell title="Settings" nav={WORKSPACE_NAV} onRefresh={() => Promise.all([connections.refetch(), ...(canCreate ? [tokens.refetch()] : [])])}>
      <McpCards tokens="A client that cannot sign in with OAuth can send an API token with selected permissions instead. Create one under API tokens below." />
      {canCreate ? (
        <ApiTokens canManage={canManage} />
      ) : (
        <SettingsCard title="API tokens">
          <Text className="text-[14px] leading-[20px] text-muted-foreground">Only workspace owners and administrators can manage API tokens.</Text>
        </SettingsCard>
      )}
      <ConnectedApps />
    </SettingsShell>
  )
}

/** Personal and service account tokens: Create token opens the form in a dialog, the new secret shows once above the list. */
function ApiTokens({ canManage }: { canManage: boolean }) {
  const tokens = useApiTokens(true)
  const projectsQuery = useProjects()
  const projects = projectsQuery.data ?? []
  const projectNames = new Map(projects.map((project) => [project.id, project.name]))
  const { revoke } = useApiTokenWrites()
  const [confirm, setConfirm] = useState<ConfirmRequest | null>(null)
  const [creating, setCreating] = useState(false)
  const [issuedToken, setIssuedToken] = useState<string>()
  const [copied, setCopied] = useState(false)
  const status = tokens.isPending ? 'Loading API tokens…' : tokens.isError ? 'API tokens could not be loaded.' : tokens.data.length === 0 ? 'No active API tokens.' : null
  return (
    <SettingsCard
      title="API tokens"
      description={canManage ? 'Personal tokens, and tokens of non-login service accounts for integrations. A secret is shown only once.' : 'Personal export tokens let another Orbit instance import your private docs, private channels and DMs. A secret is shown only once.'}
      actions={<Button label="Create token" onPress={() => setCreating(true)} />}
      flush
    >
      {issuedToken ? (
        <View accessibilityLiveRegion="polite" className="m-4 gap-2.5 rounded-lg border border-primary bg-primary/10 p-3">
          <Text className="font-noto-semibold text-[12px] leading-[16px]">Copy this token now. You cannot see it again.</Text>
          <View className="flex-row items-center gap-2">
            <Text selectable className="min-w-0 flex-1 font-mono text-[12px] leading-[16px]">
              {issuedToken}
            </Text>
            <Button
              label={copied ? 'Copied' : 'Copy'}
              icon="copy"
              variant="outline"
              onPress={() => void Clipboard.setStringAsync(issuedToken).then((done) => setCopied(done), () => setCopied(false))}
            />
          </View>
        </View>
      ) : null}
      <View className={issuedToken ? 'border-t border-border' : ''}>
        {status ? (
          <SettingsRow first>
            <Text className={`text-[14px] leading-[20px] ${tokens.isError ? 'text-destructive' : 'text-foreground'}`}>{status}</Text>
          </SettingsRow>
        ) : null}
        {tokens.data?.map((token, index) => (
          <TokenRow
            key={token.id}
            token={token}
            first={index === 0}
            projectNames={projectNames}
            disabled={revoke.isPending}
            onRevoke={() => setConfirm({ title: `Revoke ${token.name}?`, description: 'The integration will lose access immediately.', confirmLabel: 'Revoke', danger: true, onConfirm: () => revoke.mutate(token.id) })}
          />
        ))}
      </View>
      <ConfirmDialog request={confirm} onClose={() => setConfirm(null)} />
      {creating ? (
        <CreateTokenDialog
          canManage={canManage}
          projects={projects}
          projectsLoading={projectsQuery.isPending}
          onClose={() => setCreating(false)}
          onCreated={(token) => {
            setIssuedToken(token)
            setCopied(false)
          }}
        />
      ) : null}
    </SettingsCard>
  )
}


function TokenRow({ token, first, projectNames, disabled, onRevoke }: { token: ApiTokenRecord; first: boolean; projectNames: ReadonlyMap<string, string>; disabled: boolean; onRevoke: () => void }) {
  const expired = isExpired(token.expires_at)
  const expiry = token.expires_at ? `${expired ? 'expired' : 'expires'} ${shortDate(token.expires_at)}` : 'never expires'
  return (
    <SettingsRow first={first}>
      <RowIcon icon="key" />
      <View className="min-w-0 flex-1 gap-0.5">
        <View className="flex-row flex-wrap items-center gap-2">
          <Text className="font-noto-medium text-[13px] text-foreground">{token.name}</Text>
          {expired ? <Badge label="Expired" tone="destructive" /> : null}
        </View>
        <Text className="text-[12px] text-muted-foreground/70">{tokenSummary(token, projectNames, relativeTime(token.created_at), expiry)}</Text>
        {/* the web's scope badges sit beside the text; a phone row has no room, so they wrap under it */}
        <View className="mt-1 flex-row flex-wrap gap-1">
          {token.scopes.map((scope) => (
            <Badge key={scope} label={scope} tone="secondary" />
          ))}
        </View>
      </View>
      <Button label="Revoke" variant="ghost" disabled={disabled} onPress={onRevoke} />
    </SettingsRow>
  )
}
