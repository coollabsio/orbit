import { useEffect, useLayoutEffect, useSyncExternalStore } from 'react'

/** What the open page shows, sent with each message so "this task" means something. */
export type AssistantEntity = { type: 'task' | 'doc' | 'mail_thread' | 'project' | 'view'; id: string }

type PanelState = { open: boolean; conversationId: string | null }

let panel: PanelState = { open: false, conversationId: null }
/** The workspace the panel's conversation belongs to; null until `useRememberedPanel` first runs. */
let panelWorkspace: string | null = null
const listeners = new Set<() => void>()
const subscribe = (listener: () => void) => {
  listeners.add(listener)
  return () => void listeners.delete(listener)
}
const setPanel = (next: PanelState) => {
  panel = next
  for (const listener of listeners) listener()
}

/** Opens the panel; with an id, on that conversation. */
export function openAssistant(conversationId?: string): void {
  setPanel({ open: true, conversationId: conversationId ?? panel.conversationId })
}

export function closeAssistant(): void {
  setPanel({ ...panel, open: false })
}

export function toggleAssistant(): void {
  setPanel({ ...panel, open: !panel.open })
}

/** Shows a conversation in the panel; `null` starts a new one. */
export function selectConversation(conversationId: string | null): void {
  setPanel({ ...panel, conversationId })
}

export function useAssistantPanel(): PanelState {
  return useSyncExternalStore(subscribe, () => panel)
}

const panelKey = (workspaceId: string) => `orbit.assistant.panel.${workspaceId}`

/**
 * Keeps the panel (open or not, and its conversation) for this tab while the workspace shows, so a reload comes back
 * to the same conversation. A link that already opened the panel (an inbox notice) wins over the remembered one.
 */
export function useRememberedPanel(workspaceId: string): void {
  useLayoutEffect(() => {
    // another workspace (the member switched, the page stayed): its own conversation, or a new chat, never the last
    // workspace's
    const switched = panelWorkspace !== null && panelWorkspace !== workspaceId
    panelWorkspace = workspaceId
    if (switched || (!panel.open && panel.conversationId === null)) {
      let restored = false
      try {
        const saved = JSON.parse(sessionStorage.getItem(panelKey(workspaceId)) ?? 'null') as Partial<PanelState> | null
        if (saved && typeof saved.open === 'boolean') {
          setPanel({ open: saved.open, conversationId: typeof saved.conversationId === 'string' ? saved.conversationId : null })
          restored = true
        }
      } catch {
        // storage off or a bad value: start closed
      }
      if (switched && !restored) setPanel({ ...panel, conversationId: null })
    }
    const save = () => {
      try {
        sessionStorage.setItem(panelKey(workspaceId), JSON.stringify(panel))
      } catch {
        // storage off or full: the panel is only not remembered
      }
    }
    save()
    return subscribe(save)
  }, [workspaceId])
}

// The entity of the page. Pages register theirs while mounted; the last one wins, so a task opened over a list
// is the context, and closing it gives the list's back.
const entities: Array<{ entity: AssistantEntity }> = []

export function currentEntity(): AssistantEntity | null {
  return entities.at(-1)?.entity ?? null
}

/** Tells the assistant what this page shows, while the calling component is mounted. */
export function useAssistantContext(entity: AssistantEntity | null): void {
  const type = entity?.type
  const id = entity?.id
  useEffect(() => {
    if (!type || !id) return
    const entry = { entity: { type, id } }
    entities.push(entry)
    return () => {
      const at = entities.indexOf(entry)
      if (at >= 0) entities.splice(at, 1)
    }
  }, [type, id])
}

/** What a task list shows: its saved view (`/views/:viewId`), else the project it filters by (`?project=`). */
export function tasksPageEntity(viewId: string | undefined, projectId: string | null): AssistantEntity | null {
  if (viewId) return { type: 'view', id: viewId }
  return projectId ? { type: 'project', id: projectId } : null
}

/** For tests: closes the panel and forgets the conversation and the entities. */
export function resetAssistantPanel(): void {
  entities.length = 0
  panelWorkspace = null
  setPanel({ open: false, conversationId: null })
}
