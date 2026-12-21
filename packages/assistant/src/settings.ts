/** A model choice as the settings forms edit it. */
export type ModelDraft = { provider: string; base_url: string; model: string; api_key: string }

/** The body of a model save or test: a base URL only for a compatible server, a key only when one is typed (left
 * out, the server keeps the saved key). */
export function modelRequestBody(draft: ModelDraft): { provider: string; base_url: string; model: string; api_key?: string } {
  const base_url = draft.provider === 'openai_compatible' ? draft.base_url.trim() : ''
  return { provider: draft.provider, base_url, model: draft.model.trim(), ...(draft.api_key ? { api_key: draft.api_key } : {}) }
}

/** Whether an empty key field keeps the saved key: the server sends a saved key only to the provider and server it
 * was saved for, so a new provider or base URL needs the key again. */
export function keepsSavedKey(saved: { provider: string; base_url: string; has_key: boolean }, draft: { provider: string; base_url: string }): boolean {
  const { base_url } = modelRequestBody({ ...draft, model: '', api_key: '' })
  return saved.has_key && saved.provider === draft.provider && saved.base_url === base_url
}
