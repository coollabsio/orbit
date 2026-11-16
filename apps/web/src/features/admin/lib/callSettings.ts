import type { CallRoute, CallSettingsBody, CallSettingsView, TurnMode } from '@orbit/api/generated/types.gen'

/** The editable part of Admin → Calls, as the form holds it. */
export type CallSettingsForm = {
  enabled: boolean
  p2p_limit: number
  route: CallRoute
  max_people: number
  turn_mode: TurnMode
  /** Comma-separated. */
  turn_urls: string
  /** Empty keeps the saved secret. */
  turn_secret: string
  camera_max_kbps: number
  screen_max_height: number
  screen_max_fps: number
}

export function callSettingsForm(view: CallSettingsView): CallSettingsForm {
  return {
    enabled: view.enabled,
    p2p_limit: view.p2p_limit,
    route: view.route,
    max_people: view.max_people,
    turn_mode: view.turn_mode,
    turn_urls: view.turn_urls.join(', '),
    turn_secret: '',
    camera_max_kbps: view.camera_max_kbps,
    screen_max_height: view.screen_max_height,
    screen_max_fps: view.screen_max_fps,
  }
}

const urls = (text: string) =>
  text
    .split(',')
    .map((url) => url.trim())
    .filter(Boolean)

/** The body of a save: the fields that differ from `saved`, without the ones an environment variable sets. */
export function callSettingsChanges(saved: CallSettingsForm, form: CallSettingsForm, locked: string[]): CallSettingsBody {
  const body: CallSettingsBody = {}
  const allowed = (field: string) => !locked.includes(field)
  if (form.enabled !== saved.enabled && allowed('enabled')) body.enabled = form.enabled
  if (form.p2p_limit !== saved.p2p_limit && allowed('p2p_limit')) body.p2p_limit = form.p2p_limit
  if (form.route !== saved.route && allowed('route')) body.route = form.route
  if (form.max_people !== saved.max_people && allowed('max_people')) body.max_people = form.max_people
  if (form.turn_mode !== saved.turn_mode && allowed('turn_mode')) body.turn_mode = form.turn_mode
  if (urls(form.turn_urls).join(',') !== urls(saved.turn_urls).join(',') && allowed('turn_urls')) body.turn_urls = urls(form.turn_urls)
  if (form.turn_secret.trim() && allowed('turn_secret')) body.turn_secret = form.turn_secret.trim()
  if (form.camera_max_kbps !== saved.camera_max_kbps) body.camera_max_kbps = form.camera_max_kbps
  if (form.screen_max_height !== saved.screen_max_height) body.screen_max_height = form.screen_max_height
  if (form.screen_max_fps !== saved.screen_max_fps) body.screen_max_fps = form.screen_max_fps
  return body
}
