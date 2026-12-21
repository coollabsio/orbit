/**
 * The assistant's calls (status, conversations, the chat stream, the AI settings) over the generated SDK, and the
 * rules of the web's assistant forms. No React. The chat stream goes through the AI SDK's transport, signed with the
 * session token as every other request.
 */
import {
  answerAssistantApprovals,
  createAssistantAutomation,
  deleteAssistantAutomation,
  listAssistantAutomationRuns,
  listAssistantAutomations,
  runAssistantAutomation,
  updateAssistantAutomation,
  cancelAssistantRun,
  listAssistantChatPrompts,
  replyAssistantHeldAnswer,
  clearAssistantMemories,
  createAssistantConversation,
  createAssistantMemory,
  deleteAssistantMemory,
  getAssistantPreferences,
  getAssistantUsage,
  listAssistantWorkspaceLimits,
  listAssistantMemories,
  saveAssistantPreferences,
  saveAssistantWorkspaceLimit,
  updateAssistantMemory,
  deleteAssistantConversation,
  getAssistantConversation,
  getAssistantInstanceSettings,
  getAssistantStatus,
  getAssistantWorkspaceSettings,
  listAssistantConversations,
  saveAssistantInstanceSettings,
  saveAssistantWorkspaceSettings,
  testAssistantInstanceModel,
  testAssistantWorkspaceModel,
  undoAssistantCall,
  uploadAssistantFile as uploadFileCall,
} from '@orbit/api/generated/sdk.gen'
import { CONTRACT_ID } from '@orbit/api/generated/contract'
import { ApiProblem } from '@orbit/api/problem'
import { modelRequestBody, requestMessage, type ChatPrompt, type ModelDraft } from '@orbit/assistant'
import type {
  AssistantAutomation,
  AssistantAutomationBody,
  AssistantAutomationPage,
  AssistantAutomationRun,
  AssistantAutomationStarted,
  AssistantCapabilities,
  AssistantConversation,
  AssistantConversationDetail,
  AssistantFile,
  AssistantInstanceBody,
  AssistantInstanceSettings,
  AssistantMemory,
  AssistantMemoryPage,
  AssistantModelBody,
  AssistantPageContext,
  AssistantPreferences,
  AssistantStatus,
  AssistantUsage,
  AssistantWorkspaceBody,
  AssistantWorkspaceLimitItem,
  AssistantWorkspaceLimits,
  AssistantWorkspaceSettings,
} from '@orbit/api/generated/types.gen'
import type { QueryClient } from '@tanstack/react-query'
import { DefaultChatTransport, type UIMessage } from 'ai'

import type { OrbitClient } from './orbit'

export type {
  AssistantAutomation,
  AssistantAutomationBody,
  AssistantAutomationPage,
  AssistantAutomationRun,
  AssistantCapabilities,
  AssistantConversation,
  AssistantConversationDetail,
  AssistantFile,
  AssistantInstanceSettings,
  AssistantMemory,
  AssistantMemoryPage,
  AssistantModelBody,
  AssistantPageContext,
  AssistantPreferences,
  AssistantStatus,
  AssistantUsage,
  AssistantWorkspaceLimitItem,
  AssistantWorkspaceSettings,
}

export const assistantKeys = {
  status: (workspaceId: string) => ['assistant', workspaceId, 'status'] as const,
  conversations: (workspaceId: string) => ['assistant', workspaceId, 'conversation-list'] as const,
  conversation: (workspaceId: string, id: string) => ['assistant', workspaceId, 'conversation', id] as const,
  settings: (workspaceId: string) => ['assistant', workspaceId, 'settings'] as const,
  instance: ['admin', 'assistant'] as const,
  memories: (workspaceId: string) => ['assistant', workspaceId, 'memories'] as const,
  preferences: (workspaceId: string) => ['assistant', workspaceId, 'preferences'] as const,
  automations: (workspaceId: string) => ['assistant', workspaceId, 'automations'] as const,
  automationRuns: (workspaceId: string, id: string) => ['assistant', workspaceId, 'automations', id, 'runs'] as const,
  usage: (workspaceId: string) => ['assistant', workspaceId, 'usage'] as const,
  workspaceLimits: ['admin', 'assistant', 'workspaces'] as const,
  /** What waits for the member in chat; with a chat conversation, its own. The live `assistant` signal refreshes them. */
  chatPrompts: (workspaceId: string, chatConversationId?: string) =>
    chatConversationId ? (['assistant', workspaceId, 'chat-prompts', chatConversationId] as const) : (['assistant', workspaceId, 'chat-prompts'] as const),
}

export async function assistantStatus(client: OrbitClient, workspaceId: string): Promise<AssistantStatus> {
  return (await getAssistantStatus({ client, path: { workspace_id: workspaceId }, throwOnError: true })).data
}

export async function conversations(client: OrbitClient, workspaceId: string): Promise<AssistantConversation[]> {
  return (await listAssistantConversations({ client, path: { workspace_id: workspaceId }, throwOnError: true })).data.conversations
}

export async function conversation(client: OrbitClient, workspaceId: string, id: string): Promise<AssistantConversationDetail> {
  return (await getAssistantConversation({ client, path: { workspace_id: workspaceId, conversation_id: id }, throwOnError: true })).data
}

export async function createConversation(client: OrbitClient, workspaceId: string): Promise<AssistantConversation> {
  return (await createAssistantConversation({ client, path: { workspace_id: workspaceId }, body: {}, throwOnError: true })).data
}

export async function deleteConversation(client: OrbitClient, workspaceId: string, id: string): Promise<void> {
  await deleteAssistantConversation({ client, path: { workspace_id: workspaceId, conversation_id: id }, throwOnError: true })
}

/** What waits for the member in a chat conversation: approvals, a question, held answers. */
export async function chatPrompts(client: OrbitClient, workspaceId: string, chatConversationId: string): Promise<ChatPrompt[]> {
  return (await listAssistantChatPrompts({ client, path: { workspace_id: workspaceId }, query: { conversation_id: chatConversationId }, throwOnError: true })).data
    .prompts as ChatPrompt[]
}

/** Approves or denies every call a conversation waits for. A refusal throws an Error with what the member reads. */
export async function answerApprovals(client: OrbitClient, workspaceId: string, conversationId: string, approved: boolean): Promise<void> {
  try {
    await answerAssistantApprovals({ client, path: { workspace_id: workspaceId, conversation_id: conversationId }, body: { approved }, throwOnError: true })
  } catch (error) {
    throw new Error(problemMessage(error instanceof Error ? error : undefined) ?? 'Orbit did not get the answer. Try again.')
  }
}

/** Posts a held answer in its thread, or sends it to the member's DM with Orbit. */
export async function replyHeld(client: OrbitClient, workspaceId: string, runId: string, to: 'channel' | 'private'): Promise<void> {
  try {
    await replyAssistantHeldAnswer({ client, path: { workspace_id: workspaceId, run_id: runId }, body: { to }, throwOnError: true })
  } catch (error) {
    throw new Error(problemMessage(error instanceof Error ? error : undefined) ?? 'The answer was not sent. Try again.')
  }
}

/** Undoes a write of a run. A refusal throws an Error with what the member reads. */
export async function undoCall(client: OrbitClient, workspaceId: string, runId: string, toolCallId: string): Promise<void> {
  try {
    await undoAssistantCall({ client, path: { workspace_id: workspaceId, run_id: runId, call_id: toolCallId }, throwOnError: true })
  } catch (error) {
    throw new Error(problemMessage(error instanceof Error ? error : undefined) ?? 'Could not undo. Try again.')
  }
}

/** After an undo: every query of the workspace (keys are [kind, workspaceId, …]) may show what the undo changed. */
export function refreshAfterUndo(queryClient: QueryClient, workspaceId: string): Promise<void> {
  return queryClient.invalidateQueries({ predicate: (query) => query.queryKey[1] === workspaceId })
}

/** The member's own memories in the workspace, and how many they may keep. */
export async function memories(client: OrbitClient, workspaceId: string): Promise<AssistantMemoryPage> {
  return (await listAssistantMemories({ client, path: { workspace_id: workspaceId }, throwOnError: true })).data
}

export async function addMemory(client: OrbitClient, workspaceId: string, content: string): Promise<AssistantMemory> {
  return (await createAssistantMemory({ client, path: { workspace_id: workspaceId }, body: { content }, throwOnError: true })).data
}

export async function editMemory(client: OrbitClient, workspaceId: string, id: string, content: string): Promise<AssistantMemory> {
  return (await updateAssistantMemory({ client, path: { workspace_id: workspaceId, memory_id: id }, body: { content }, throwOnError: true })).data
}

export async function deleteMemory(client: OrbitClient, workspaceId: string, id: string): Promise<void> {
  await deleteAssistantMemory({ client, path: { workspace_id: workspaceId, memory_id: id }, throwOnError: true })
}

export async function clearMemories(client: OrbitClient, workspaceId: string): Promise<void> {
  await clearAssistantMemories({ client, path: { workspace_id: workspaceId }, throwOnError: true })
}

/** The member's own automations in the workspace, and how many they may keep. */
export async function automations(client: OrbitClient, workspaceId: string): Promise<AssistantAutomationPage> {
  return (await listAssistantAutomations({ client, path: { workspace_id: workspaceId }, throwOnError: true })).data
}

export async function createAutomation(client: OrbitClient, workspaceId: string, body: AssistantAutomationBody): Promise<AssistantAutomation> {
  return (await createAssistantAutomation({ client, path: { workspace_id: workspaceId }, body, throwOnError: true })).data
}

export async function updateAutomation(client: OrbitClient, workspaceId: string, id: string, body: AssistantAutomationBody): Promise<AssistantAutomation> {
  return (await updateAssistantAutomation({ client, path: { workspace_id: workspaceId, automation_id: id }, body, throwOnError: true })).data
}

export async function deleteAutomation(client: OrbitClient, workspaceId: string, id: string): Promise<void> {
  await deleteAssistantAutomation({ client, path: { workspace_id: workspaceId, automation_id: id }, throwOnError: true })
}

/** Starts a run now; its conversation opens in the assistant. */
export async function runAutomation(client: OrbitClient, workspaceId: string, id: string): Promise<AssistantAutomationStarted> {
  return (await runAssistantAutomation({ client, path: { workspace_id: workspaceId, automation_id: id }, throwOnError: true })).data
}

/** The latest runs of an automation, newest first. */
export async function automationRuns(client: OrbitClient, workspaceId: string, id: string): Promise<AssistantAutomationRun[]> {
  return (await listAssistantAutomationRuns({ client, path: { workspace_id: workspaceId, automation_id: id }, throwOnError: true })).data.runs
}

export async function preferences(client: OrbitClient, workspaceId: string): Promise<AssistantPreferences> {
  return (await getAssistantPreferences({ client, path: { workspace_id: workspaceId }, throwOnError: true })).data
}

export async function savePreferences(client: OrbitClient, workspaceId: string, body: AssistantPreferences): Promise<AssistantPreferences> {
  return (await saveAssistantPreferences({ client, path: { workspace_id: workspaceId }, body, throwOnError: true })).data
}

/** This month's messages and tokens per member, with the limits (Workspace settings → AI). */
export async function usage(client: OrbitClient, workspaceId: string): Promise<AssistantUsage> {
  return (await getAssistantUsage({ client, path: { workspace_id: workspaceId }, throwOnError: true })).data
}

/** Admin → AI: every workspace's messages on the instance model this month, the busiest first, with its own limit. */
export async function workspaceLimits(client: OrbitClient): Promise<AssistantWorkspaceLimits> {
  return (await listAssistantWorkspaceLimits({ client, throwOnError: true })).data
}

/** An installation admin's monthly limit for the workspace; null uses the instance's. */
export async function saveWorkspaceLimit(client: OrbitClient, workspaceId: string, limit: number | null): Promise<void> {
  await saveAssistantWorkspaceLimit({ client, path: { workspace_id: workspaceId }, body: { runs_per_month_override: limit }, throwOnError: true })
}

/** Who saved a memory, as the web's Account → Assistant says it. */
export function memorySource(memory: AssistantMemory): string {
  return memory.source === 'assistant' ? 'Saved by the assistant' : 'Written by you'
}

/** Stops the run. The open stream then ends with the run's last state. */
export async function cancelRun(client: OrbitClient, workspaceId: string, id: string): Promise<void> {
  await cancelAssistantRun({ client, path: { workspace_id: workspaceId, conversation_id: id }, throwOnError: true })
}

export async function workspaceAI(client: OrbitClient, workspaceId: string): Promise<AssistantWorkspaceSettings> {
  return (await getAssistantWorkspaceSettings({ client, path: { workspace_id: workspaceId }, throwOnError: true })).data
}

export async function saveWorkspaceAI(client: OrbitClient, workspaceId: string, body: AssistantWorkspaceBody): Promise<AssistantWorkspaceSettings> {
  return (await saveAssistantWorkspaceSettings({ client, path: { workspace_id: workspaceId }, body, throwOnError: true })).data
}

export async function testWorkspaceAI(client: OrbitClient, workspaceId: string, body: AssistantModelBody): Promise<AssistantCapabilities> {
  return (await testAssistantWorkspaceModel({ client, path: { workspace_id: workspaceId }, body, throwOnError: true })).data
}

export async function instanceAI(client: OrbitClient): Promise<AssistantInstanceSettings> {
  return (await getAssistantInstanceSettings({ client, throwOnError: true })).data
}

export async function saveInstanceAI(client: OrbitClient, body: AssistantInstanceBody): Promise<AssistantInstanceSettings> {
  return (await saveAssistantInstanceSettings({ client, body, throwOnError: true })).data
}

export async function testInstanceAI(client: OrbitClient, body: AssistantModelBody): Promise<AssistantCapabilities> {
  return (await testAssistantInstanceModel({ client, body, throwOnError: true })).data
}

/** Uploads a file (a part from `uploadPart`) for the next message. */
export async function uploadAssistantFile(client: OrbitClient, workspaceId: string, part: Blob): Promise<AssistantFile> {
  const call = uploadFileCall({
    client,
    path: { workspace_id: workspaceId },
    body: { file: part },
    throwOnError: true,
    // the generated serializer turns anything but a Blob into JSON; the app's `File` only implements Blob
    bodySerializer: (body) => {
      const form = new FormData()
      form.append('file', (body as { file: Blob }).file)
      return form
    },
  })
  try {
    return (await call).data
  } catch (error) {
    throw new Error(error instanceof ApiProblem && error.detail ? error.detail : 'Upload failed.')
  }
}

/** The full URL of a file the member gave the assistant (its `url` is a path), read with the session token. */
export function assistantFileUrl(server: string, path: string): string {
  return `${server.replace(/\/+$/, '')}${path}`
}

/** The chat and stream URLs of one conversation. */
export function assistantPaths(server: string, workspaceId: string, conversationId: string): { messages: string; stream: string } {
  const base = `${server}/api/v1/workspaces/${encodeURIComponent(workspaceId)}/assistant/conversations/${encodeURIComponent(conversationId)}`
  return { messages: `${base}/messages`, stream: `${base}/stream` }
}

/**
 * The chat transport of one conversation. The server keeps the history: a send carries only the last message (the
 * person's new message, or the assistant message with their approvals and answers) and the screen's context. A
 * reconnect asks for the run's stream, which replays the message and then follows the run. The session's headers
 * (its token, and a Cloudflare Access service token when the account has one) are read for each request, never put
 * in a URL.
 */
export function assistantTransport(options: {
  server: string
  headers: () => Record<string, string>
  workspaceId: string
  conversationId: string
  context: () => AssistantPageContext
  fetch?: typeof globalThis.fetch
}) {
  const paths = assistantPaths(options.server, options.workspaceId, options.conversationId)
  return new DefaultChatTransport<UIMessage>({
    api: paths.messages,
    fetch: options.fetch,
    headers: () => ({ 'X-Orbit-Contract': CONTRACT_ID, ...options.headers() }),
    // a continuation sends only the answered calls (requestMessage)
    prepareSendMessagesRequest: ({ messages }) => ({ body: { message: requestMessage(messages[messages.length - 1]), context: options.context() } }),
    prepareReconnectToStreamRequest: () => ({ api: paths.stream }),
  })
}

// the app's screens that are not one entity
const NOT_ENTITIES: Record<string, readonly string[]> = {
  tasks: ['views', 'trash', 'project', 'settings', 'view'],
  docs: ['search', 'trash', 'form'],
  mail: ['compose'],
}
const ENTITY_TYPE: Record<string, string> = { tasks: 'task', docs: 'doc', mail: 'mail_thread' }

// the query keys of a screen that say what it lists (the task list's project and preset)
const LIST_PARAMS = ['project', 'view'] as const

/** The screen the assistant opens from: its path, with the list it shows (`/tasks?project=…`). */
export function assistantFrom(pathname: string, params: Record<string, string | string[] | undefined>): string {
  const query = LIST_PARAMS.flatMap((key) => {
    const value = params[key]
    return typeof value === 'string' && value ? [`${key}=${encodeURIComponent(value)}`] : []
  })
  return query.length ? `${pathname}?${query.join('&')}` : pathname
}

/**
 * What the assistant is told about the open screen: its path, and the task, doc or mail thread it shows, or the
 * saved view or project its task list shows.
 */
export function pageContext(from: string): AssistantPageContext {
  const [pathname = '', query = ''] = from.split('?')
  const [area, id, ...rest] = pathname.split('/').filter(Boolean)
  if (area === 'tasks' && id === 'view' && rest.length === 1) return { route: from, entity: { type: 'view', id: decodeURIComponent(rest[0]!) } }
  // React Native's URLSearchParams cannot read: the one key is read by hand
  const project = /(?:^|&)project=([^&]+)/.exec(query)?.[1]
  if (area === 'tasks' && !id && project) return { route: from, entity: { type: 'project', id: decodeURIComponent(project) } }
  const type = area ? ENTITY_TYPE[area] : undefined
  if (!type || !id || rest.length || NOT_ENTITIES[area].includes(id)) return { route: from, entity: null }
  return { route: from, entity: { type, id: decodeURIComponent(id) } }
}

/** The server's words for a refused request. The transport puts the response body in the error's message. */
export function problemMessage(error: Error | undefined): string | null {
  if (!error) return null
  try {
    const problem = JSON.parse(error.message) as { detail?: unknown; title?: unknown }
    if (typeof problem.detail === 'string' && problem.detail) return problem.detail
    if (typeof problem.title === 'string' && problem.title) return problem.title
  } catch {
    // a network error or a plain-text message
  }
  // fetch fails with the platform's own words when the server cannot be reached
  if (/network request failed|failed to fetch|networkerror|load failed/i.test(error.message)) {
    return "Orbit can't be reached. Check your connection and try again."
  }
  return error.message || 'The assistant could not answer.'
}

export type { ModelDraft }

export const PROVIDERS = [
  { value: 'anthropic', label: 'Anthropic' },
  { value: 'openai', label: 'OpenAI' },
  { value: 'openai_compatible', label: 'OpenAI-compatible' },
] as const

export const MODEL_PLACEHOLDER: Record<string, string> = { anthropic: 'claude-sonnet-5-5', openai: 'Model ID', openai_compatible: 'llama3.1' }

/** The form as a save or test body. An empty key field keeps the saved key: the body leaves `api_key` out. */
export function modelBody(draft: ModelDraft): AssistantModelBody {
  return modelRequestBody(draft) as AssistantModelBody
}

/** What a passed test found: tools always (the server refuses a model without them), images and PDFs when read. */
export function connectedText(capabilities: AssistantCapabilities): string {
  const extras = [capabilities.images && 'images', capabilities.pdfs && 'PDFs'].filter(Boolean)
  return `Connected — tools supported${extras.length ? `, reads ${extras.join(' and ')}` : ''}`
}

/** The workspace's own model as the server has it, to send back unchanged (the key stays when left out). */
export function savedOverride(settings: AssistantWorkspaceSettings): AssistantModelBody | null {
  return settings.use_instance ? null : { provider: settings.provider, base_url: settings.base_url, model: settings.model }
}
