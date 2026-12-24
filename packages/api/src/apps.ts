import { configureWorkspaceApp, listWorkspaceApps } from './generated/sdk.gen'
import type { AppEndpoint } from './generated/types.gen'
import type { Client } from './generated/client'

export const appDefaults: AppEndpoint = {
  id: '',
  account_id: '',
  channel_id: '',
  status_id: '',
  assignee_id: '',
  enabled: true,
  sample: '',
  mode: 'review',
  title_field: 'title',
  id_field: '',
  url_field: '',
  auth: 'hmac',
  header: 'X-Webhook-Token',
  description_template: '',
  filter_field: 'event',
  event_filter: '',
}

export function workspaceApps(client: Client, workspace_id: string) {
  const options = { client, path: { workspace_id }, throwOnError: true } as const
  return {
    queryKey: ['workspace-apps', workspace_id] as const,
    queryFn: async () => (await listWorkspaceApps(options)).data,
    command: async (action: string, name = '', endpoint = appDefaults) =>
      (await configureWorkspaceApp({ ...options, body: { action, name, endpoint } })).data,
  }
}

export const appTemplates = {
  Custom: appDefaults,
  Owlee: { ...appDefaults, id_field: 'issue.id', title_field: 'issue.title', url_field: 'issue.url', event_filter: 'issue.new,issue.regressed' },
  Sentry: { ...appDefaults, id_field: 'data.issue.id', title_field: 'data.issue.title', url_field: 'data.issue.web_url', event_filter: '' },
  Grafana: { ...appDefaults, id_field: 'groupKey', title_field: 'title', url_field: 'externalURL', event_filter: '' },
}
export const mappingLabels = {
  title_field: 'Title field or template',
  description_template: 'Task description template',
  id_field: 'Group by field (optional)',
  url_field: 'Source URL field',
  filter_field: 'Filter field',
  event_filter: 'Allowed values',
}
export const mappingHelp = {
  title_field: 'Use a field path such as issue.title or a template such as [{{level}}] {{message}}.',
  description_template: 'Use text with {{field.path}} for values from the event. Leave blank for no description.',
  id_field: 'Use a stable ID such as issue.id to group events. Leave blank for one item per distinct payload.',
  url_field: 'Optional field with an HTTP or HTTPS link to the source.',
  filter_field: 'Choose a JSON field such as data.severity. The default is event.',
  event_filter: 'Enter exact values separated by commas. Leave blank to accept all events.',
}
export const authOptions = [
  { value: 'hmac', label: 'HMAC-SHA256 signature' },
  { value: 'bearer', label: 'Bearer token' },
  { value: 'header', label: 'Secret in a custom header' },
]
export function authLabel(e: AppEndpoint) {
  return e.auth === 'header' ? e.header : e.auth === 'bearer' ? 'Authorization: Bearer' : 'HMAC-SHA256'
}
export function samplePaths(e: AppEndpoint) {
  return e.sample.startsWith('Fields: ') ? e.sample.slice(8).split(', ').filter(Boolean) : []
}
export function previewMapping(e: AppEndpoint) {
  const pattern = e.title_field.includes('{{') ? e.title_field : '{{' + e.title_field + '}}'
  return [pattern, e.mode === 'notify' ? '' : e.description_template]
    .filter(Boolean)
    .join(' — ')
    .replace(/{{ *([a-zA-Z0-9_.$-]+) *}}/g, '‹$1›')
}
export const mappingFields = Object.keys(mappingLabels) as Array<keyof typeof mappingLabels>
export const deliveryModes = [
  { value: 'review', label: 'Review in chat' },
  { value: 'notify', label: 'Notify only' },
  { value: 'automatic', label: 'Create a task automatically' },
]
export function canSaveEndpoint(e: AppEndpoint) {
  if (e.auth === 'header' && !/^x-(?!forwarded-|(?:request-id|real-ip|orbit-contract|correlation-id)$)[a-z0-9-]{1,60}$/i.test(e.header ?? '')) return false
  return !!((e.channel_id || e.mode === 'automatic') && e.title_field.trim() && (e.mode === 'notify' || e.status_id))
}

export const agentEvents = [
  { value: 'agent.assigned', label: 'Task assigned to this agent' },
  { value: 'agent.unassigned', label: 'Task unassigned from this agent' },
  { value: 'agent.comment', label: 'Comment on an assigned task' },
  { value: 'agent.mentioned', label: 'Mention in a task comment' },
  { value: 'agent.chat_mention', label: 'Mention in any joined channel' },
  { value: 'agent.dm', label: 'Direct message to this agent' },
] as const
