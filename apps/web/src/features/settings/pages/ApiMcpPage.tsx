import { useState } from 'react'
import { Key } from 'reicon-react'
import { McpServerCards } from '@/features/settings/pages/AgenticPage'
import { OAuthConnections } from '@/features/auth/components/OAuthConnections'
import { confirmAction } from '@/components/common/confirmAction'
import { Badge } from '@/components/ui/badge'
import { Button } from '@/components/ui/button'
import { relativeTime, shortDate } from '@/lib/format'
import { useCan } from '@/features/workspaces/permissions'
import { useWorkspace } from '@/features/workspaces/workspaceContext'
import { useProjects } from '@/features/tasks/api/projects'
import { SettingsCard } from '@/components/common/SettingsCard'
import { RowIcon, SettingsRow } from '@/features/settings/components/SettingsParts'
import { CreateTokenDialog, IssuedToken } from '@/features/settings/components/CreateTokenDialog'
import { useApiTokens, useRevokeApiToken } from '@/features/settings/api/apiTokens'
import { LoadingText } from '@/components/ui/spinner'

function isExpired(expiresAt?: string | null) {
  return expiresAt != null && new Date(expiresAt).getTime() <= Date.now()
}

/** Workspace settings → API & MCP: the MCP address, client setup, this workspace's API tokens and the connected apps. */
export function ApiMcpPage() {
  return <>
    <McpServerCards tokens={<>A client that cannot sign in with OAuth can send an API token with selected permissions instead. Create one under API tokens below.</>} />
    <ApiTokens />
    <OAuthConnections />
  </>
}

function ApiTokens() {
  const { workspace } = useWorkspace()
  const canManage = useCan('api_tokens.manage')
  const canExportPersonal = useCan('workspace.export_personal')
  const tokens = useApiTokens(workspace.id, canManage || canExportPersonal)
  const projects = useProjects(workspace.id, canManage).data ?? []
  const revokeToken = useRevokeApiToken(workspace.id)
  const projectNames = new Map(projects.map((project) => [project.id, project.name]))
  const [creating, setCreating] = useState(false)
  const [issuedToken, setIssuedToken] = useState<string>()

  if (!canManage && !canExportPersonal) return <SettingsCard title="API tokens"><p className="m-0 text-muted-foreground">Only workspace owners and administrators can manage API tokens.</p></SettingsCard>

  return <SettingsCard title="API tokens" description={canManage ? 'Personal tokens, tokens of non-login service accounts for integrations, and tokens of agents (created on the Agents page). A secret is shown only once.' : 'Personal export tokens let another Orbit instance import your private docs, private channels and DMs. A secret is shown only once.'} actions={<Button type="button" onClick={() => setCreating(true)}>Create token</Button>} flush>
    {issuedToken ? <IssuedToken key={issuedToken} token={issuedToken} /> : null}
    <div className={issuedToken ? 'flex flex-col divide-y border-t' : 'flex flex-col divide-y'}>
      {tokens.isPending ? <SettingsRow><LoadingText>Loading API tokens…</LoadingText></SettingsRow> : null}
      {tokens.isError ? <SettingsRow role="alert">API tokens could not be loaded.</SettingsRow> : null}
      {tokens.data?.length === 0 ? <SettingsRow>No active API tokens.</SettingsRow> : null}
      {tokens.data?.map((token) => <SettingsRow className="flex-nowrap" key={token.id}>
        <RowIcon><Key /></RowIcon>
        <div className="flex min-w-0 flex-1 flex-col gap-2 sm:flex-row sm:items-center sm:gap-3">
          <div className="flex min-w-0 flex-1 flex-col gap-0.5"><span className="flex items-center gap-2 text-[0.8125rem] font-medium text-foreground">{token.name}{isExpired(token.expires_at) ? <Badge variant="destructive">Expired</Badge> : null}</span><span className="text-xs text-muted-foreground/70">{token.agent_name ? `Agent: ${token.agent_name}` : token.service_account_name ? `Service account: ${token.service_account_name}` : 'Personal token'} · <code>{token.token_prefix}…</code> · {token.all_projects ? 'All projects · ' : token.project_ids.length ? `${token.project_ids.map((id) => projectNames.get(id) ?? 'Unavailable project').join(', ')} · ` : null}{token.expires_at ? `${isExpired(token.expires_at) ? 'expired' : 'expires'} ${shortDate(token.expires_at)}` : 'never expires'} · created {relativeTime(token.created_at)}</span></div>
          {/* Phones have no room beside the text, so the badges go under it, as in the mobile app. */}
          <span className="flex flex-wrap gap-1">{token.scopes.map((scope) => <Badge variant="secondary" key={scope}>{scope}</Badge>)}</span>
        </div>
        <Button variant="ghost" type="button" disabled={revokeToken.isPending} onClick={async () => { if (await confirmAction({ title: `Revoke ${token.name}?`, description: 'The integration will lose access immediately.', confirmLabel: 'Revoke', danger: true })) revokeToken.mutate(token.id) }}>Revoke</Button>
      </SettingsRow>)}
    </div>
    {creating ? <CreateTokenDialog canManage={canManage} onClose={() => setCreating(false)} onCreated={setIssuedToken} /> : null}
  </SettingsCard>
}
