import { toast } from 'sonner'
import { ApiProblem } from '@orbit/api/problem'
import { useState, type FormEvent, type ReactNode } from 'react'
import { Copy } from 'reicon-react'
import { Dialog, DialogContent, DialogDescription, DialogFooter, DialogHeader, DialogTitle } from '@/components/ui/dialog'
import { Button } from '@/components/ui/button'
import { Checkbox } from '@/components/ui/checkbox'
import { Field, FieldContent, FieldLabel, FieldTitle } from '@/components/ui/field'
import { Input } from '@/components/ui/input'
import { Label } from '@/components/ui/label'
import { Select, SelectContent, SelectItem, SelectTrigger, SelectValue } from '@/components/ui/select'
import { useWorkspace } from '@/features/workspaces/workspaceContext'
import { useProjects } from '@/features/tasks/api/projects'
import { InfoTip } from '@/components/common/InfoTip'
import { AccessPicker, ProjectPicker, type ScopeResource } from '@/components/common/ScopeAccess'
import { FieldGrid, RequiredMark } from '@/features/settings/components/SettingsParts'
import { useCreateApiToken } from '@/features/settings/api/apiTokens'
import type { ApiTokenScope } from '@orbit/api/generated/types.gen'
import { writeClipboard } from '@/lib/clipboard'
import { cn } from 'cn'

const EXPIRATION_OPTIONS = [
  { value: 'never', label: 'Never expires' },
  { value: '7', label: '7 days' },
  { value: '30', label: '30 days' },
  { value: '90', label: '90 days' },
  { value: '365', label: '1 year' },
] as const

type ExpirationValue = typeof EXPIRATION_OPTIONS[number]['value']

/** An export scope stands alone on a personal token, so it is a kind of token, not an access level. */
const TOKEN_KINDS = [
  { value: 'access', label: 'Tasks, docs, chat and mail', description: 'For scripts, bots and AI clients.' },
  { value: 'workspace:export', label: 'Workspace export', description: 'Lets another Orbit instance import this workspace as you see it: tasks, docs, chat and files.' },
  { value: 'workspace:export:personal', label: 'Personal export', description: 'Lets another Orbit instance import only your private docs, your private channels and your DMs.' },
] as const

type TokenKind = typeof TOKEN_KINDS[number]['value']

/** The member a token acts as, when it is not the person who creates it. */
export interface TokenAgent {
  id: string
  name: string
}

function tokenResources(serviceAccount: boolean, agent: boolean, projects: ReactNode): ScopeResource<ApiTokenScope>[] {
  const whose = agent ? 'the agent’s' : 'your'
  return [
    { name: 'Tasks', hint: 'In the selected projects. Write includes delete.', read: 'tasks:read', write: 'tasks:write', details: projects },
    { name: 'Docs', hint: `Including ${whose} private docs`, read: 'docs:read', write: 'docs:write', disabled: serviceAccount },
    { name: 'Chat', hint: agent ? 'Send messages and replies in conversations the agent has joined.' : 'Including your private channels and DMs. Read only.', read: 'chat:read', write: agent ? 'chat:write' : undefined, disabled: serviceAccount },
    { name: 'Mail', hint: `${agent ? 'The agent’s' : 'Your'} mailboxes, drafts and mail settings. Write includes sending mail.`, read: 'mail:read', write: 'mail:write', disabled: serviceAccount },
  ]
}

/**
 * Creates an API token: a personal one, a service account's, or (with `agent`) one that acts as that agent. An agent's
 * token has access scopes only: no export kind, no service account and no webhook management.
 */
export function CreateTokenDialog({ canManage, integration, agent, onClose, onCreated }: {
  canManage: boolean
  integration?: string; agent?: TokenAgent
  onClose: () => void
  onCreated: (token: string) => void
}) {
  const { workspace } = useWorkspace()
  const createToken = useCreateApiToken(workspace.id)
  const projectsQuery = useProjects(workspace.id, canManage)
  const projects = projectsQuery.data ?? []
  const [name, setName] = useState(integration ?? '')
  const [projectIds, setProjectIds] = useState<string[]>([])
  const [allProjects, setAllProjects] = useState(false)
  const [scopes, setScopes] = useState<ApiTokenScope[]>(['tasks:read'])
  const [chosenKind, setKind] = useState<TokenKind>('access')
  const kind: TokenKind = agent ? 'access' : canManage ? chosenKind : 'workspace:export:personal'
  const [chosenServiceAccount, setServiceAccount] = useState(Boolean(integration))
  const serviceAccount = !agent && chosenServiceAccount
  const [expiration, setExpiration] = useState<ExpirationValue>('never')

  const access = kind === 'access'
  const kindDescription = TOKEN_KINDS.find((option) => option.value === kind)?.description
  // Projects only limit task access, so a token without a task scope needs none.
  const taskScope = access && scopes.some((scope) => scope.startsWith('tasks:'))
  const ready = name.trim() !== '' && (!access || (scopes.length > 0 && (!taskScope || allProjects || projectIds.length > 0)))

  // A service account has task access only, so selecting it drops the docs, chat, mail and webhook scopes.
  function selectServiceAccount(checked: boolean) {
    setServiceAccount(checked)
    if (!checked) return
    const taskScopes = scopes.filter((scope) => scope.startsWith('tasks:'))
    setScopes(taskScopes.length ? taskScopes : ['tasks:read'])
  }

  async function submit(event: FormEvent) {
    event.preventDefault()
    if (!ready) return
    const issued = await createToken.mutateAsync({ name: name.trim(), projectIds: taskScope && !allProjects ? projectIds : [], allProjects: taskScope && allProjects, scopes: access ? scopes : [kind], serviceAccount: access && serviceAccount, agentId: agent?.id, expiresInDays: expiration === 'never' ? null : Number(expiration) })
    onCreated(issued.token)
    onClose()
  }

  const description = agent
    ? `The token acts as ${agent.name}: what it does shows as made by the agent. The secret is shown only once.`
    : integration ? 'This token gives the integration access to tasks. Copy the secret when it appears.' : canManage ? 'Create a personal token or an integration token. The secret is shown only once.' : `${kindDescription} Paste it with this workspace's URL in the other instance. The secret is shown only once.`

  // A pending creation calls onClose when it ends, so a dialog closed earlier could close the next one: wait for it.
  return <Dialog open onOpenChange={(open) => { if (!open && !createToken.isPending) onClose() }}>
    <DialogContent className="sm:max-w-2xl">
      <DialogHeader>
        <DialogTitle>{agent ? `Create token for ${agent.name}` : integration ? `Create token for ${integration}` : 'Create API token'}</DialogTitle>
        <DialogDescription>{description}</DialogDescription>
      </DialogHeader>
      <form id="api-token-form" onSubmit={(event) => void submit(event).catch(() => undefined)}>
        <FieldGrid>
        <Field><FieldLabel htmlFor="api-token-name">Name <RequiredMark /></FieldLabel><Input readOnly={!!integration} id="api-token-name" autoFocus value={name} maxLength={100} onChange={(event) => setName(event.target.value)} placeholder={access ? 'GitHub sync' : 'Orbit import'} /></Field>
        <Field>
          <FieldLabel htmlFor="api-token-expiration">Expiration</FieldLabel>
          {/* `items` lets Select.Value render the option label instead of the raw value. */}
          <Select items={EXPIRATION_OPTIONS} value={expiration} onValueChange={(value) => setExpiration(value as ExpirationValue)}>
            <SelectTrigger id="api-token-expiration" aria-label="Expiration">
              <SelectValue />
            </SelectTrigger>
            <SelectContent>
              {EXPIRATION_OPTIONS.map((option) => <SelectItem key={option.value} value={option.value}>{option.label}</SelectItem>)}
            </SelectContent>
          </Select>
        </Field>
        {canManage && !agent && !integration ? <Field className="min-[900px]:col-span-2">
          <FieldLabel htmlFor="api-token-kind" className="items-center gap-1.5">Token type {kindDescription ? <InfoTip text={kindDescription} /> : null}</FieldLabel>
          <Select items={TOKEN_KINDS} value={kind} onValueChange={(value) => setKind(value as TokenKind)}>
            <SelectTrigger id="api-token-kind" aria-label="Token type">
              <SelectValue />
            </SelectTrigger>
            <SelectContent>
              {TOKEN_KINDS.map((option) => <SelectItem key={option.value} value={option.value}>{option.label}</SelectItem>)}
            </SelectContent>
          </Select>
        </Field> : null}
        {access ? <>
        {/* a choice card: the whole card toggles the checkbox and tints while checked */}
        {agent || integration ? null : <FieldLabel className="min-[900px]:col-span-2">
          <Field orientation="horizontal">
            <Checkbox checked={serviceAccount} onCheckedChange={selectServiceAccount} />
            <FieldContent>
              <FieldTitle className="gap-1.5">Use an integration <InfoTip text="The token name identifies the integration. Use the same name to reuse an existing integration. Integration tokens can access tasks only and do not send notifications." /></FieldTitle>
            </FieldContent>
          </Field>
        </FieldLabel>}
        <div className="min-[900px]:col-span-2">
          <AccessPicker id="api-token-access" resources={tokenResources(serviceAccount, Boolean(agent), taskScope ? <>
            <ProjectPicker id="api-token-projects" projects={projects} selected={projectIds} onChange={setProjectIds} all={allProjects} onAllChange={setAllProjects} empty={projectsQuery.isPending ? 'Loading projects…' : projects.length ? undefined : 'This workspace has no active projects.'} />
            {scopes.includes('tasks:write') && !agent ? <Label className="mt-3 flex items-start gap-2">
              <Checkbox className="mt-0.5" checked={scopes.includes('tasks:import')} onCheckedChange={(checked) => setScopes(checked ? [...scopes, 'tasks:import'] : scopes.filter((scope) => scope !== 'tasks:import'))} />
              <span className="grid gap-0.5">Import mode<span className="text-xs font-normal text-muted-foreground">Keeps original dates, numbers and authors. Sends no notifications.</span></span>
            </Label> : null}
          </> : null)} scopes={scopes} onChange={(next) => setScopes(next.includes('tasks:write') ? next : next.filter((scope) => scope !== 'tasks:import'))} />
          {serviceAccount || agent ? null : <Label className="mt-3 flex items-center gap-2">
            <Checkbox checked={scopes.includes('webhooks:manage')} onCheckedChange={(checked) => setScopes(checked ? [...scopes, 'webhooks:manage'] : scopes.filter((scope) => scope !== 'webhooks:manage'))} />
            Manage webhooks <InfoTip text="Lists, creates, changes and deletes the workspace's outgoing webhooks through the REST API. Works only while you are a workspace owner or admin." />
          </Label>}
        </div>
        </> : null}
        {createToken.isError ? <p className="m-0 text-destructive min-[900px]:col-span-2" role="alert">{createToken.error instanceof ApiProblem && createToken.error.status === 409 ? createToken.error.detail : 'The API token could not be created.'}</p> : null}
        </FieldGrid>
      </form>
      <DialogFooter>
        <Button variant="outline" type="button" disabled={createToken.isPending} onClick={onClose}>Cancel</Button>
        <Button type="submit" form="api-token-form" disabled={createToken.isPending || !ready}>Create token</Button>
      </DialogFooter>
    </DialogContent>
  </Dialog>
}

/** The secret of a token just created, with a copy button. It is shown once; key it by the token so "Copied" resets. */
export function IssuedToken({ token, className }: { token: string; className?: string }) {
  const [copied, setCopied] = useState(false)
  return <div data-slot="issued-token" className={cn('m-4 grid gap-2.5 rounded-lg border border-primary bg-primary/10 p-3 text-xs', className)} role="status">
    <strong>Copy this token now. You cannot see it again.</strong>
    <div className="flex items-center gap-2">
      <code className="min-w-0 flex-1 [overflow-wrap:anywhere] select-all">{token}</code>
      <Button variant="outline" type="button" onClick={() => { void writeClipboard(token).then(() => { setCopied(true); toast('Token copied') }, () => toast.error('Could not copy the token.')) }}><Copy className="size-4" /> {copied ? 'Copied' : 'Copy'}</Button>
    </div>
  </div>
}
