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
import { ActionSheet, ConfirmDialog, Dialog, type ConfirmRequest, type SheetAction } from './Dialog'
import { useState } from 'react'
import { View } from 'react-native'
import { useMutation, useQuery } from '@tanstack/react-query'
import { useOrbit } from '../../orbit-context'
import { useMembers, useProjects } from '../../queries'
import { Button, IconButton, Input, Text } from '../../ui'
import { CreateTokenDialog } from './CreateTokenDialog'
import { Note, Select, SettingsCard, SettingsRow, SmallOutlineButton } from './Shell'

export function Integrations({ canCreateToken, onCreated }: { canCreateToken: boolean; onCreated: (token: string) => void }) {
  const { client, workspaceId } = useOrbit()
  const api = workspaceApps(client, workspaceId)
  const apps = useQuery(api)
  const projects = useProjects()
  const [expanded, setExpanded] = useState('')
  const [name, setName] = useState('')
  const [adding, setAdding] = useState(false)
  const [tokenFor, setTokenFor] = useState('')
  const [selected, setSelected] = useState<AppChoice | null>(null)
  const actions: SheetAction[] = []
  if (selected) {
    if (selected.group !== 'Built-in') {
      actions.push({
        label: expanded === selected.id ? 'Close' : 'Manage',
        icon: 'settings',
        onPress: () => setExpanded(expanded === selected.id ? '' : selected.id),
      })
    }
    if (canCreateToken) actions.push({ label: 'Create token', icon: 'key', onPress: () => setTokenFor(selected.name) })
  }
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
      actions={
        <Button
          label={adding ? 'Cancel' : 'New integration'}
          onPress={() => {
            create.reset()
            setAdding(!adding)
          }}
        />
      }
    >
      {adding && (
        <View className="gap-2">
          <Input label="Integration name" maxLength={80} value={name} onChangeText={setName} />
          <Button label="Create integration" disabled={!name.trim() || create.isPending} onPress={() => create.mutate()} />
          {create.isError && <Note error>{create.error.message}</Note>}
        </View>
      )}
      {apps.isPending && <Note loading>Loading integrations…</Note>}
      {apps.isError && <Note error>Could not load integrations.</Note>}
      {apps.data?.accounts.length === 0 && !adding && <Note>No integrations yet.</Note>}
      {apps.data?.accounts.map((app, index) => (
        <View key={app.id}>
          <SettingsRow first={index === 0}>
            <View className="flex-1">
              <Text>{app.name}</Text>
              <Note>{app.group}</Note>
            </View>
            {app.group !== 'Built-in' || canCreateToken ? <IconButton icon="more" label={`Actions for ${app.name}`} onPress={() => setSelected(app)} /> : null}
          </SettingsRow>
          {apps.data && expanded === app.id && app.group !== 'Built-in' && <Incoming app={app} data={apps.data} refresh={apps.refetch} />}
        </View>
      ))}
      <ActionSheet visible={selected !== null} title={selected?.name} actions={actions} onClose={() => setSelected(null)} />
      {tokenFor ? (
        <CreateTokenDialog
          canManage
          integration={tokenFor}
          projects={projects.data ?? []}
          projectsLoading={projects.isPending}
          onClose={() => setTokenFor('')}
          onCreated={(value) => {
            onCreated(value)
            void apps.refetch()
          }}
        />
      ) : null}
    </SettingsCard>
  )
}

function Incoming({ app, data, refresh }: { app: AppChoice; data: AppDirectory; refresh: () => Promise<unknown> }) {
  const { client, workspaceId, session } = useOrbit()
  const members = useMembers()
  const api = workspaceApps(client, workspaceId)
  const companion = data.companions.find((entry) => entry.id === app.id)?.group ?? ''
  const [form, set] = useState<AppEndpoint>()
  const [template, setTemplate] = useState<keyof typeof appTemplates>('Custom')
  const [issued, setIssued] = useState<AppResult>()
  const [confirm, setConfirm] = useState<ConfirmRequest | null>(null)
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
  return (
    <View className="gap-2">
      <Select
        label="Default agent for new webhooks"
        value={companion}
        options={[
          { value: '', label: 'No linked agent' },
          ...(members.data ?? []).filter((m) => m.agent).map((m) => ({ value: m.user_id, label: m.display_name })),
        ]}
        onChange={link}
      />
      <SmallOutlineButton label="Add incoming webhook" onPress={() => preset('Custom')} />
      {hooks.length > 0 && <SmallOutlineButton label="Refresh activity" onPress={() => void refresh()} />}
      {form && (
        <Dialog
          visible
          title={'Incoming webhook · ' + app.name}
          onClose={() => set(undefined)}
          footer={
            <Button
              label={form.id ? 'Save mapping' : 'Create webhook'}
              disabled={!canSaveEndpoint(form) || save.isPending}
              onPress={() => save.mutate({ action: form.id ? 'mapping' : 'incoming', endpoint: form })}
            />
          }
        >
          {!form.id && (
            <>
              <Select
                label="Template"
                value={template}
                options={Object.keys(appTemplates).map((value) => ({ value, label: value }))}
                onChange={(v) => preset(v as keyof typeof appTemplates)}
              />
              <Select label="Authentication" value={form.auth ?? 'hmac'} options={authOptions} onChange={(auth) => set({ ...form, auth })} />
              {form.auth === 'header' && (
                <Input
                  label="Header name"
                  autoCapitalize="none"
                  autoCorrect={false}
                  value={form.header ?? ''}
                  onChangeText={(header) => set({ ...form, header })}
                />
              )}
              <Select label="Mode" value={form.mode} options={deliveryModes} onChange={(mode) => set({ ...form, mode })} />
              <Select
                label="Channel"
                value={form.channel_id}
                placeholder="Select channel"
                options={[
                  { value: '', label: form.mode === 'automatic' ? 'No channel' : 'Select channel' },
                  ...data.channels.map((c) => ({ value: c.id, label: '#' + c.name })),
                ]}
                onChange={(channel_id) => set({ ...form, channel_id })}
              />
              {form.mode !== 'notify' && (
                <>
                  <Select
                    label="Project and status"
                    value={form.status_id}
                    placeholder="Select status"
                    options={data.statuses.map((s) => ({ value: s.id, label: s.group + ' · ' + s.name }))}
                    onChange={(status_id) => set({ ...form, status_id })}
                  />
                  <Select
                    label="Assign to"
                    value={form.assignee_id}
                    options={[{ value: '', label: 'Unassigned' }, ...(members.data ?? []).map((m) => ({ value: m.user_id, label: m.display_name }))]}
                    onChange={(assignee_id) => set({ ...form, assignee_id })}
                  />
                </>
              )}
            </>
          )}
          {!!form.sample && <Text selectable>{form.sample}</Text>}
          {mappingFields
            .filter((key) => key !== 'description_template' || form.mode !== 'notify')
            .map((key) => (
              <View key={key} className="gap-1">
                {samplePaths(form).length > 0 && key !== 'event_filter' && key !== 'description_template' && (
                  <Select
                    label={mappingLabels[key] + ' from sample'}
                    value={form[key] ?? ''}
                    options={samplePaths(form).map((value) => ({ value, label: value }))}
                    onChange={(value) => set({ ...form, [key]: value })}
                  />
                )}
                <Input
                  label={mappingLabels[key]}
                  help={mappingHelp[key]}
                  autoCapitalize="none"
                  autoCorrect={false}
                  value={form[key] ?? (key === 'filter_field' ? 'event' : '')}
                  onChangeText={(text) => set({ ...form, [key]: text })}
                />
              </View>
            ))}
          <Note>Preview · {previewMapping(form)}</Note>
          {!form.id && canSaveEndpoint(form) && !save.isPending && (
            <SmallOutlineButton label="Capture sample first" onPress={() => save.mutate({ action: 'capture', endpoint: form })} />
          )}
          {save.isError && <Note error>{save.error.message}</Note>}
        </Dialog>
      )}
      {!form && save.isError && <Note error>{save.error.message}</Note>}
      {hooks.map((endpoint) => (
        <View key={endpoint.id} className="gap-2 rounded-lg border border-border p-3">
          <Text>
            {endpoint.channel_id ? '#' + data.channels.find((c) => c.id === endpoint.channel_id)?.name : 'Task only'} · {authLabel(endpoint)} ·{' '}
            {endpoint.mode} · {endpoint.enabled ? 'Enabled' : 'Paused'}
          </Text>
          <Note>{endpoint.last_received_at ? 'Last received ' + new Date(endpoint.last_received_at).toLocaleString() : 'No events received'}</Note>
          <Text selectable>
            {session.server}/api/v1/hooks/apps/{endpoint.id}
          </Text>
          {issued?.id === endpoint.id && (
            <>
              <Text selectable>Copy this secret now. {issued.secret}</Text>
              <SmallOutlineButton label="Dismiss" onPress={() => setIssued(undefined)} />
            </>
          )}
          <View className="flex-row flex-wrap gap-2">
            <SmallOutlineButton label="Edit mapping" onPress={() => set(endpoint)} />
            <SmallOutlineButton
              label="Revoke webhook"
              onPress={() =>
                setConfirm({
                  title: 'Revoke this webhook?',
                  description: 'This URL and its alert buttons will stop working.',
                  confirmLabel: 'Revoke',
                  danger: true,
                  onConfirm: () => save.mutate({ action: 'revoke', endpoint }),
                })
              }
            />
            <SmallOutlineButton
              label={endpoint.enabled ? 'Pause' : 'Resume'}
              onPress={() => save.mutate({ action: endpoint.enabled ? 'pause' : 'resume', endpoint })}
            />
            <SmallOutlineButton
              label="Rotate secret"
              onPress={() =>
                setConfirm({
                  title: 'Rotate secret?',
                  description: 'The current secret stops working immediately.',
                  confirmLabel: 'Rotate',
                  onConfirm: () => save.mutate({ action: 'rotate', endpoint }),
                })
              }
            />
            {endpoint.enabled && <SmallOutlineButton label="Capture next event" onPress={() => save.mutate({ action: 'listen', endpoint })} />}
          </View>
          {!!endpoint.sample && <Text selectable>{endpoint.sample}</Text>}
          {data.activity
            .filter((a) => a.id === endpoint.id)
            .slice(0, 5)
            .map((a, i) => (
              <Note key={i}>
                {a.group} · {a.name}
              </Note>
            ))}
        </View>
      ))}
      <ConfirmDialog request={confirm} onClose={() => setConfirm(null)} />
    </View>
  )
}
