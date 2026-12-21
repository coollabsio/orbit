import { actionTitle } from './parts'

/** What waits for the member from the assistant in chat: approvals, a question, a held answer, or Orbit at work on
 * an answer (the API's record). */
export interface ChatPrompt {
  run_id: string
  /** The assistant conversation: approvals go to it, and Open in assistant opens it. */
  conversation_id: string
  chat_conversation_id: string
  /** null in the DM with Orbit. */
  thread_root_id?: string | null
  kind: 'approval' | 'input' | 'held' | 'working'
  calls: Array<{ id: string; tool: string; input?: unknown }>
  /** The held answer. */
  text: string
  expires_at: number
  /** When the run started (milliseconds). */
  started_at?: number
}

/** The prompts a chat view shows: a thread its own, the conversation all of them (answers go to threads). */
export function promptsHere(prompts: readonly ChatPrompt[], threadRootId: string | null): ChatPrompt[] {
  return threadRootId === null ? [...prompts] : prompts.filter((prompt) => prompt.thread_root_id === threadRootId)
}

/** The line at the top of a prompt. `inChannel`: it shows under the channel, not in its thread. */
export function promptHeading(prompt: ChatPrompt, { inChannel = false }: { inChannel?: boolean } = {}): string {
  switch (prompt.kind) {
    case 'working':
      return inChannel && prompt.thread_root_id ? 'Orbit is answering in the thread' : 'Orbit is answering'
    case 'held':
      return 'Only you can see this answer'
    case 'input':
      return 'Orbit has a question'
  }
  if (prompt.calls.length === 1) {
    const action = actionTitle(prompt.calls[0].tool)
    return `Orbit asks to ${action.charAt(0).toLowerCase()}${action.slice(1)}`
  }
  return `Orbit asks to make ${prompt.calls.length} changes`
}

/** Why an answer is held, under its heading. */
export const heldReason = 'It shows things that some people in this conversation cannot see.'
