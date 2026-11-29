/**
 * Writes src/ui/icons.gen.ts with the Outline SVG markup of the reicon icons the web chrome uses, and the Orbit logo.
 * reicon-react renders through React DOM, so the app renders this markup with react-native-svg instead.
 * Run: bun apps/mobile/scripts/generate-icons.ts
 */
import { existsSync, readFileSync, writeFileSync } from 'node:fs'
import { createRequire } from 'node:module'
import { dirname, resolve } from 'node:path'

/** App icon name → reicon component name (the same one the web imports). */
const ICONS = {
  home: 'Home2',
  call: 'Call',
  callSlash: 'CallSlash',
  phoneHangup: 'PhoneHangup',
  microphone: 'Microphone2',
  microphoneSlash: 'MicrophoneSlash',
  headphones: 'Headphones',
  video: 'Video',
  videoSlash: 'VideoSlash',
  speaker: 'VolumeHigh',
  cameraRotate: 'CameraRotate',
  tasks: 'TaskSquare',
  docs: 'DocumentText',
  chat: 'Message',
  mail: 'Sms',
  inbox: 'Notification',
  directInbox: 'DirectInbox',
  settings: 'Setting2',
  user: 'User',
  search: 'Search4',
  plus: 'Add',
  send: 'Send2',
  back: 'ArrowLeft',
  arrowUp: 'ArrowUp',
  chevronLeft: 'ChevronLeft',
  chevronRight: 'ChevronRight',
  chevronDown: 'ChevronDown',
  check: 'Check',
  checkCircle: 'TickCircle',
  circle: 'RecordCircle',
  logout: 'Logout',
  hashtag: 'Hashtag',
  lock: 'Lock',
  calendar: 'Calendar',
  calendarTick: 'CalendarTick',
  danger: 'Danger',
  timer: 'Timer',
  admin: 'SecurityUser',
  layer: 'Layer',
  menu: 'Menu',
  sun: 'Sun',
  moon: 'Moon',
  filter: 'Filter',
  display: 'Setting4',
  more: 'MoreH',
  edit: 'Edit',
  brush: 'Brush',
  people: 'People',
  userAdd: 'UserAdd',
  relation: 'Hierarchy',
  subIssue: 'Hierarchy2',
  tag: 'Tag',
  attach: 'Paperclip2',
  smile: 'SmileCircle',
  at: 'At',
  star: 'Star',
  comment: 'Comment',
  trash: 'Trash',
  close: 'Xmark',
  shield: 'ShieldTick',
  keyboard: 'Keyboard',
  driver: 'Driver',
  square: 'Stop',
} as const

const output = resolve(import.meta.dir, '../src/ui/icons.gen.ts')
const reicon = dirname(createRequire(import.meta.url).resolve('reicon-react/package.json'))

/** Icons the web also draws with `weight="Filled"`, as `<name>Filled`. */
const FILLED = { hashtagFilled: 'Hashtag', lockFilled: 'Lock', starFilled: 'Star' } as const

function outline(component: string, weight: 'O' | 'F' = 'O'): string {
  const source = readFileSync(resolve(reicon, 'icons', `${component}.js`), 'utf8')
  const markup = new RegExp(`\\b${weight}:\\s*\`([^\`]*)\``).exec(source)?.[1]
  if (!markup) throw new Error(`reicon ${component} has no ${weight === 'O' ? 'Outline' : 'Filled'} weight`)
  return `<svg xmlns="http://www.w3.org/2000/svg" viewBox="0 0 24 24" fill="none">${markup}</svg>`
}

/** Every reicon icon the web imports, under its camelCase name, so a screen can use any icon the web uses. */
function webIcons(): Record<string, string> {
  const found: Record<string, string> = {}
  const glob = new Bun.Glob('**/*.{ts,tsx}')
  for (const file of glob.scanSync(resolve(import.meta.dir, '../../web/src'))) {
    const source = readFileSync(resolve(import.meta.dir, '../../web/src', file), 'utf8')
    for (const [, list] of source.matchAll(/import\s*\{([^}]+)\}\s*from\s*['"]reicon-react['"]/g)) {
      for (const part of list.split(',')) {
        const component = part.replace(/^\s*type\s+/, '').split(/\s+as\s+/)[0].trim()
        if (/^[A-Z]/.test(component) && existsSync(resolve(reicon, 'icons', `${component}.js`))) found[component[0].toLowerCase() + component.slice(1)] = component
      }
    }
  }
  return found
}

const curated = new Set<string>(Object.values(ICONS))
const all: Record<string, string> = { ...ICONS }
for (const [name, component] of Object.entries(webIcons())) {
  if (!curated.has(component) && !(name in all)) all[name] = component
}
const entries = [...Object.entries(all).map(([name, component]) => [name, component, 'O'] as const), ...Object.entries(FILLED).map(([name, component]) => [name, component, 'F'] as const)]
  .sort(([a], [b]) => a.localeCompare(b))
  .map(([name, component, weight]) => `  /** reicon ${component}${weight === 'F' ? ' (Filled)' : ''} */\n  ${name}: ${JSON.stringify(outline(component, weight))},`)

/** The pixel "O" of the web's sign-in card, as the web serves it. */
const logo = readFileSync(resolve(import.meta.dir, '../../web/public/logo.svg'), 'utf8').trim()

writeFileSync(
  output,
  `// Generated from reicon-react (Outline weight; *Filled names are the Filled weight) and apps/web/public/logo.svg. Do not edit.
// Regenerate: bun apps/mobile/scripts/generate-icons.ts

export const icons = {
${entries.join('\n')}
} as const

export type IconName = keyof typeof icons

export const logo = ${JSON.stringify(logo)}
`,
)
console.log(`Wrote ${entries.length} icons to ${output}`)
