import { MoreH } from 'reicon-react'
import { DropdownMenu, DropdownMenuContent, DropdownMenuItem, DropdownMenuTrigger } from '@/components/ui/dropdown-menu'
import type { AppChoice, AppDirectory, AppEndpoint, AppResult } from '@orbit/api/generated/types.gen'
import {
  workspaceApps,
  authLabel,
  authOptions,
  mappingHelp,
  previewMapping,
  samplePaths,
  appTemplates,
  deliveryModes,
  mappingFields,
  mappingLabels,
  canSaveEndpoint,
} from '@orbit/api/apps'
import { Dialog, DialogContent, DialogFooter, DialogHeader, DialogTitle } from '@/components/ui/dialog'
import { InfoTip } from '@/components/common/InfoTip'
import { confirmAction } from '@/components/common/confirmAction'
import { useWorkspace } from '@/features/workspaces/workspaceContext'
import { useMembers } from '@/features/workspaces/api'
import { useState } from 'react'
import { useMutation, useQuery } from '@tanstack/react-query'
import { apiClient } from '@/api/client'
import { SettingsCard } from '@/components/common/SettingsCard'
import { Button } from '@/components/ui/button'
import { Input } from '@/components/ui/input'
import { SettingsRow } from '../components/SettingsParts'
import { CreateTokenDialog, IssuedToken } from '../components/CreateTokenDialog'

export function Integrations({ workspaceId, canCreateToken }: { workspaceId: string; canCreateToken: boolean }) {
  const api = workspaceApps(apiClient, workspaceId)
  const apps = useQuery(api)
  const [expanded, setExpanded] = useState('')
  const [name, setName] = useState('')
  const [adding, setAdding] = useState(false)
  const [tokenFor, setTokenFor] = useState('')
  const [secret, setSecret] = useState('')
  const create = useMutation({
    mutationFn: () => api.command('create', name.trim()),
    onSuccess: async (created) => {
      setExpanded(created.id)
      setName('')
      setAdding(false)
      await apps.refetch()
    },
  })
  return (
    <SettingsCard
      title="Integrations"
      description="Connect services to this workspace. Existing integrations keep their tokens and history. Webhooks work without an API token."
      flush
      actions={
        <Button
          onClick={() => {
            create.reset()
            setAdding(!adding)
          }}
        >
          {adding ? 'Cancel' : 'New integration'}
        </Button>
      }
    >
      {adding && (
        <form
          className="flex flex-wrap gap-2 p-4"
          onSubmit={(event) => {
            event.preventDefault()
            create.mutate()
          }}
        >
          <Input
            autoFocus
            className="min-w-40 flex-1"
            aria-label="Integration name"
            placeholder="Integration name"
            maxLength={80}
            value={name}
            onChange={(event) => setName(event.target.value)}
          />
          <Button type="submit" disabled={!name.trim() || create.isPending}>
            Create integration
          </Button>
          {create.isError && (
            <p role="alert" className="basis-full text-destructive">
              {create.error.message}
            </p>
          )}
        </form>
      )}
      {apps.isPending && <SettingsRow>Loading integrations…</SettingsRow>}
      {apps.isError && <SettingsRow role="alert">Could not load integrations.</SettingsRow>}
      {apps.data?.accounts.length === 0 && !adding && <SettingsRow>No integrations yet.</SettingsRow>}
      {secret && <IssuedToken key={secret} token={secret} />}
      <div className="divide-y">
        {apps.data?.accounts.map((app) => (
          <div key={app.id}>
            <SettingsRow>
              <div className="min-w-0 flex-1">
                <div className="truncate font-medium">{app.name}</div>
                <div className="text-xs text-muted-foreground">{app.group}</div>
              </div>
              {(app.group !== 'Built-in' || canCreateToken) && (
                <DropdownMenu>
                  <DropdownMenuTrigger render={<Button variant="ghost" size="icon-sm" aria-label={`Actions for ${app.name}`} />}>
                    <MoreH />
                  </DropdownMenuTrigger>
                  <DropdownMenuContent align="end" className="w-auto min-w-40">
                    {app.group !== 'Built-in' && (
                      <DropdownMenuItem onClick={() => setExpanded(expanded === app.id ? '' : app.id)}>
                        {expanded === app.id ? 'Close' : 'Manage'}
                      </DropdownMenuItem>
                    )}
                    {canCreateToken && <DropdownMenuItem onClick={() => setTokenFor(app.name)}>Create token</DropdownMenuItem>}
                  </DropdownMenuContent>
                </DropdownMenu>
              )}
            </SettingsRow>
            {apps.data && expanded === app.id && app.group !== 'Built-in' && <Incoming app={app} data={apps.data} refresh={apps.refetch} />}
          </div>
        ))}
      </div>
      {tokenFor && (
        <CreateTokenDialog
          canManage
          integration={tokenFor}
          onClose={() => setTokenFor('')}
          onCreated={(value) => {
            setSecret(value)
            void apps.refetch()
          }}
        />
      )}
    </SettingsCard>
  )
}

function Incoming({ app, data, refresh }: { app: AppChoice; data: AppDirectory; refresh: () => Promise<unknown> }) {
  const { workspace } = useWorkspace()
  const members = useMembers(workspace.id)
  const api = workspaceApps(apiClient, workspace.id)
  const companion = data.companions.find((entry) => entry.id === app.id)?.group ?? ''
  const [form, set] = useState<AppEndpoint>()
  const [template, setTemplate] = useState<keyof typeof appTemplates>('Custom')
  const [issued, setIssued] = useState<AppResult>()
  const save = useMutation({
    mutationFn: ({ action, endpoint }: { action: string; endpoint: AppEndpoint }) => api.command(action, '', endpoint),
    onSuccess: async (result) => {
      if (result.secret) setIssued(result)
      set(undefined)
      await refresh()
    },
  })
  function preset(value: keyof typeof appTemplates) {
    setTemplate(value)
    set({ ...appTemplates[value], account_id: app.id, assignee_id: companion })
  }
  function link(assignee_id: string) {
    save.mutate({ action: 'link', endpoint: { ...appTemplates.Custom, account_id: app.id, assignee_id } })
  }
  const hooks = data.incoming.filter((entry) => entry.account_id === app.id)
  const select = (label: string, value: string, options: { value: string; label: string }[], change: (value: string) => void) => (
    <label className="grid gap-1 text-xs font-medium">
      {label}
      <select className="h-9 w-full min-w-0 rounded-md border bg-background px-2 text-sm" value={value} onChange={(e) => change(e.target.value)}>
        {options.map((item) => (
          <option key={item.value} value={item.value}>
            {item.label}
          </option>
        ))}
      </select>
    </label>
  )
  return (
    <div className="grid min-w-0 grid-cols-1 gap-3 px-4 pb-4">
      {select(
        'Default agent for new webhooks',
        companion,
        [{ value: '', label: 'No linked agent' }, ...(members.data ?? []).filter((m) => m.agent).map((m) => ({ value: m.id, label: m.name }))],
        link,
      )}
      <div className="flex flex-wrap gap-2">
        <Button variant="outline" size="sm" onClick={() => preset('Custom')}>
          Add incoming webhook
        </Button>
        {!!hooks.length && (
          <Button variant="ghost" size="sm" onClick={() => void refresh()}>
            Refresh activity
          </Button>
        )}
      </div>
      {form && (
        <Dialog
          open
          onOpenChange={(open) => {
            if (!open) set(undefined)
          }}
        >
          <DialogContent className="sm:max-w-xl">
            <DialogHeader>
              <DialogTitle className="break-all pr-6">Incoming webhook · {app.name}</DialogTitle>
            </DialogHeader>
            <div className="grid gap-3 sm:grid-cols-2">
              {!form.id && (
                <>
                  {select(
                    'Template',
                    template,
                    Object.keys(appTemplates).map((value) => ({ value, label: value })),
                    (v) => preset(v as keyof typeof appTemplates),
                  )}
                  {select('Authentication', form.auth ?? 'hmac', authOptions, (auth) => set({ ...form, auth }))}
                  {form.auth === 'header' && (
                    <label className="grid gap-1 text-xs font-medium">
                      Header name
                      <Input value={form.header ?? ''} onChange={(e) => set({ ...form, header: e.target.value })} />
                    </label>
                  )}
                  {select('Mode', form.mode, deliveryModes, (mode) => set({ ...form, mode }))}
                  {select(
                    'Channel',
                    form.channel_id,
                    [
                      { value: '', label: form.mode === 'automatic' ? 'No channel' : 'Select channel' },
                      ...data.channels.map((c) => ({ value: c.id, label: '#' + c.name })),
                    ],
                    (channel_id) => set({ ...form, channel_id }),
                  )}
                  {form.mode !== 'notify' && (
                    <>
                      {select(
                        'Project and status',
                        form.status_id,
                        [{ value: '', label: 'Select status' }, ...data.statuses.map((s) => ({ value: s.id, label: s.group + ' · ' + s.name }))],
                        (status_id) => set({ ...form, status_id }),
                      )}
                      {select(
                        'Assign to',
                        form.assignee_id,
                        [{ value: '', label: 'Unassigned' }, ...(members.data ?? []).map((m) => ({ value: m.id, label: m.name }))],
                        (assignee_id) => set({ ...form, assignee_id }),
                      )}
                    </>
                  )}
                </>
              )}
              {form.id && form.sample && <code className="sm:col-span-2 break-all text-xs">{form.sample}</code>}
              <datalist id="sample-fields">
                {samplePaths(form).map((field) => (
                  <option key={field} value={field} />
                ))}
              </datalist>
              {mappingFields
                .filter((key) => key !== 'description_template' || form.mode !== 'notify')
                .map((key) => (
                  <label key={key} className="grid gap-1 text-xs font-medium">
                    <span>
                      {mappingLabels[key]} <InfoTip text={mappingHelp[key]} />
                    </span>
                    <Input
                      list={key === 'event_filter' ? undefined : 'sample-fields'}
                      value={form[key] ?? (key === 'filter_field' ? 'event' : '')}
                      onChange={(e) => set({ ...form, [key]: e.target.value })}
                    />
                  </label>
                ))}
              <output className="sm:col-span-2 break-words text-xs text-muted-foreground">Preview · {previewMapping(form)}</output>
            </div>
            {save.isError && <p role="alert">{save.error.message}</p>}
            <DialogFooter>
              <Button variant="outline" onClick={() => set(undefined)}>
                Cancel
              </Button>
              {!form.id && (
                <Button
                  variant="outline"
                  disabled={!canSaveEndpoint(form) || save.isPending}
                  onClick={() => save.mutate({ action: 'capture', endpoint: form })}
                >
                  Capture sample first
                </Button>
              )}
              <Button
                disabled={!canSaveEndpoint(form) || save.isPending}
                onClick={() => save.mutate({ action: form.id ? 'mapping' : 'incoming', endpoint: form })}
              >
                {form.id ? 'Save mapping' : 'Create webhook'}
              </Button>
            </DialogFooter>
          </DialogContent>
        </Dialog>
      )}
      {!form && save.isError && <p role="alert">{save.error.message}</p>}
      {hooks.map((endpoint) => (
        <div key={endpoint.id} className="grid min-w-0 grid-cols-1 gap-2 rounded-lg border p-3 text-xs">
          <strong>
            {endpoint.channel_id ? '#' + data.channels.find((c) => c.id === endpoint.channel_id)?.name : 'Task only'} · {authLabel(endpoint)} ·{' '}
            {endpoint.mode} · {endpoint.enabled ? 'Enabled' : 'Paused'}
          </strong>
          <span className="text-muted-foreground">
            {endpoint.last_received_at ? 'Last received ' + new Date(endpoint.last_received_at).toLocaleString() : 'No events received'}
          </span>
          <code className="select-all break-all">
            {location.origin}/api/v1/hooks/apps/{endpoint.id}
          </code>
          {issued?.id === endpoint.id && (
            <div role="status">
              Copy this secret now. <code className="select-all break-all">{issued.secret}</code>{' '}
              <Button variant="ghost" size="sm" onClick={() => setIssued(undefined)}>
                Dismiss
              </Button>
            </div>
          )}
          <div className="flex flex-wrap gap-2">
            <Button size="sm" variant="outline" onClick={() => set(endpoint)}>
              Edit mapping
            </Button>
            <Button
              size="sm"
              variant="outline"
              onClick={async () => {
                if (
                  await confirmAction({
                    title: 'Revoke this webhook?',
                    description: 'This URL and its alert buttons will stop working.',
                    confirmLabel: 'Revoke',
                    danger: true,
                  })
                )
                  save.mutate({ action: 'revoke', endpoint })
              }}
            >
              Revoke webhook
            </Button>
            {[endpoint.enabled ? 'pause' : 'resume', 'rotate', ...(endpoint.enabled ? ['listen'] : [])].map((action) => (
              <Button
                key={action}
                size="sm"
                disabled={save.isPending}
                variant="outline"
                onClick={async () => {
                  if (
                    action === 'rotate' &&
                    !(await confirmAction({
                      title: 'Rotate secret?',
                      description: 'The current secret stops working immediately.',
                      confirmLabel: 'Rotate',
                    }))
                  )
                    return
                  save.mutate({ action, endpoint })
                }}
              >
                {action === 'listen' ? 'Capture next event' : action === 'rotate' ? 'Rotate secret' : action === 'pause' ? 'Pause' : 'Resume'}
              </Button>
            ))}
          </div>
          {endpoint.sample && <code className="break-all">{endpoint.sample}</code>}
          {data.activity
            .filter((a) => a.id === endpoint.id)
            .slice(0, 5)
            .map((a, i) => (
              <div key={i} className="truncate">
                {a.group} · {a.name}
              </div>
            ))}
        </div>
      ))}
    </div>
  )
}
