// HTTP and WebSocket client of scripts/go-upgrade-test.sh: seeds an Orbit server through its API and dumps what it
// reads back, so two servers on the same data can be compared.
//
//   bun scripts/go-upgrade-test.ts seed <base-url> <setup-token> <state.json>
//   bun scripts/go-upgrade-test.ts dump <base-url> <state.json> <out.json>
//   bun scripts/go-upgrade-test.ts compare <a.json> <b.json> [--restored]
//
// The server runs in production mode behind a (pretend) TLS proxy: every request sends `X-Forwarded-Proto: https`
// from a trusted address, and the cookie requests send the public origin as `Origin`.
import { createHash } from 'node:crypto'
import { readFileSync, writeFileSync } from 'node:fs'
import * as Y from 'yjs'
import * as syncProtocol from 'y-protocols/sync'
import * as encoding from 'lib0/encoding'
import * as decoding from 'lib0/decoding'

const ORIGIN = 'https://orbit.test'
const EMAIL = 'root@example.com'
const PASSWORD = 'Upgrade-test-pass-1'

type State = {
  workspace: string
  project: string
  tasks: string[]
  page: string
  database: string
  conversation: string
  token: string
  backup: string
  mailbox: string | null
  attachment: string
  pageFile: string
}

class Client {
  cookie = ''
  constructor(readonly base: string, readonly token = '') {}

  async raw(method: string, path: string, init: { json?: unknown; form?: FormData; auth?: 'cookie' | 'token' } = {}) {
    const headers: Record<string, string> = { 'X-Forwarded-Proto': 'https' }
    if ((init.auth ?? 'cookie') === 'cookie') {
      headers.Origin = ORIGIN
      if (this.cookie) headers.Cookie = this.cookie
    } else {
      headers.Authorization = `Bearer ${this.token}`
    }
    let body: BodyInit | undefined
    if (init.json !== undefined) {
      headers['Content-Type'] = 'application/json'
      body = JSON.stringify(init.json)
    } else if (init.form) {
      body = init.form
    }
    const response = await fetch(this.base + path, { method, headers, body, redirect: 'manual' })
    const cookie = response.headers.getSetCookie().find((c) => c.startsWith('__Host-orbit_session='))
    if (cookie) this.cookie = cookie.split(';')[0]!
    return response
  }

  async json<T = any>(method: string, path: string, init: Parameters<Client['raw']>[2] = {}): Promise<T> {
    const response = await this.raw(method, path, init)
    const text = await response.text()
    if (!response.ok) throw new Error(`${method} ${path}: ${response.status} ${text}`)
    return (text ? JSON.parse(text) : null) as T
  }

  async login() {
    await this.json('POST', '/api/v1/auth/login', { json: { email: EMAIL, password: PASSWORD } })
  }
}

function file(name: string, text: string, type = 'text/plain') {
  const form = new FormData()
  form.append('file', new File([text], name, { type }))
  return form
}

async function seed(base: string, setupToken: string, statePath: string) {
  const c = new Client(base)
  await c.json('POST', '/api/v1/setup/complete', {
    json: { token: setupToken, email: EMAIL, display_name: 'Root User', password: PASSWORD },
  })
  await c.login()
  const workspace = (await c.json('POST', '/api/v1/workspaces', { json: { name: 'Upgrade Test' } })).id as string
  const w = `/api/v1/workspaces/${workspace}`
  const p = `/api/public/v1/workspaces/${workspace}`

  const issued = await c.json('POST', `${w}/api-tokens`, {
    json: {
      name: 'upgrade token',
      all_projects: true,
      scopes: ['tasks:read', 'tasks:write', 'docs:read', 'docs:write', 'chat:read', 'mail:read', 'mail:write'],
    },
  })
  const t = new Client(base, issued.token)

  const project = (await t.json('POST', `${p}/projects`, { json: { name: 'Upgrade', key: 'UPG' }, auth: 'token' })).id
  const statuses = (await c.json('GET', `${w}/projects/${project}/statuses`)).items as any[]
  const tasks: string[] = []
  for (const [i, status] of statuses.slice(0, 3).entries()) {
    const task = await c.json('POST', `${w}/tasks`, {
      json: {
        project_id: project,
        status_id: status.id,
        title: `Task ${i + 1} with ümlaut and emoji 🚀`,
        priority: ['high', 'medium', 'low'][i],
        description: `# Heading ${i + 1}\n\nA **bold** paragraph with a [link](https://example.com).\n\n- item one\n- item two\n\n\`\`\`rust\nfn main() {}\n\`\`\``,
      },
    })
    tasks.push(task.id)
  }
  await c.json('POST', `${w}/tasks/${tasks[0]}/comments`, { json: { body: 'First comment on the task' } })
  const attachment = (
    await t.json('POST', `${p}/tasks/${tasks[0]}/attachments`, { form: file('notes.txt', 'attachment bytes\n'), auth: 'token' })
  ).id

  const page = (
    await t.json('POST', `${p}/docs`, {
      json: {
        title: 'Upgrade page',
        markdown: '# Page heading\n\nSome *text* in a page.\n\n1. first\n2. second\n\n> a quote\n\n- [ ] open todo\n- [x] done todo',
      },
      auth: 'token',
    })
  ).id
  const pageFile = (
    await t.json('POST', `${p}/docs/${page}/files`, { form: file('page.csv', 'a,b\n1,2\n', 'text/csv'), auth: 'token' })
  ).id
  await t.json('POST', `${p}/docs/${page}/comments`, { json: { body: 'A page comment', quote: 'Some' }, auth: 'token' }).catch((e) =>
    console.error(`page comment skipped: ${e.message}`),
  )

  const database = (
    await t.json('POST', `${p}/databases`, {
      json: {
        title: 'Upgrade database',
        properties: [
          { name: 'Amount', type: 'number' },
          { name: 'Done', type: 'checkbox' },
          { name: 'Notes', type: 'text' },
        ],
      },
      auth: 'token',
    })
  ).id
  for (const [i, title] of ['Row one', 'Row two'].entries()) {
    await t.json('POST', `${p}/docs/${database}/rows`, {
      json: { title, values: { Amount: (i + 1) * 10, Done: i === 0, Notes: `note ${i}` }, markdown: `Row ${i} body` },
      auth: 'token',
    })
  }

  const conversation = (await c.json('POST', `${w}/chat/conversations`, { json: { name: 'upgrade', kind: 'public' } })).result.id
  const first = (
    await c.json('POST', `${w}/chat/conversations/${conversation}/messages`, { json: { body: 'Hello from Rust', nonce: 'n1' } })
  ).result.id
  await c.json('POST', `${w}/chat/conversations/${conversation}/messages`, {
    json: { body: 'A reply in the thread', nonce: 'n2', thread_root_id: first },
  })
  await c.json('PUT', `${w}/chat/messages/${first}/reactions/${encodeURIComponent('👍')}`)

  let mailbox: string | null = null
  try {
    await c.json('PUT', '/api/v1/admin/mail', { json: { mail_enabled: true } })
    const domain = (await c.json('POST', `${w}/mail/domains`, { json: { name: 'upgrade.example' } })).id
    mailbox = (
      await c.json('POST', `${w}/mail/mailboxes`, {
        json: { kind: 'shared', name: 'Support', domain_id: domain, local_part: 'support' },
      })
    ).id
  } catch (error) {
    console.error(`mail skipped: ${(error as Error).message}`)
  }

  const backup = (await c.json('POST', '/api/v1/admin/backups')).id
  const state: State = { workspace, project, tasks, page, database, conversation, token: issued.token, backup, mailbox, attachment, pageFile }
  writeFileSync(statePath, JSON.stringify(state, null, 2))
  console.log(`seeded workspace ${workspace}, backup ${backup}`)
}

// The y-sync state of a page or task description, as the editor sees it after the first sync.
async function collab(c: Client, workspace: string, kind: 'page' | 'task', id: string, epoch: string) {
  const { ticket } = await c.json('POST', '/api/v1/auth/socket-ticket', { json: { kind, id } })
  const url = `${c.base.replace(/^http/, 'ws')}/api/v1/workspaces/${workspace}/${kind}s/${id}/collab?v=1&epoch=${encodeURIComponent(epoch)}&ticket=${encodeURIComponent(ticket)}`
  const doc = new Y.Doc()
  const socket = new WebSocket(url, { headers: { 'X-Forwarded-Proto': 'https', Origin: ORIGIN } } as any)
  socket.binaryType = 'arraybuffer'
  await new Promise<void>((resolve, reject) => {
    const timer = setTimeout(() => reject(new Error(`${kind} ${id}: no sync step 2 in 10 s`)), 10_000)
    socket.onopen = () => {
      const e = encoding.createEncoder()
      encoding.writeVarUint(e, 0)
      syncProtocol.writeSyncStep1(e, doc)
      socket.send(encoding.toUint8Array(e))
    }
    socket.onmessage = (event) => {
      const d = decoding.createDecoder(new Uint8Array(event.data as ArrayBuffer))
      if (decoding.readVarUint(d) !== 0) return
      const reply = encoding.createEncoder()
      encoding.writeVarUint(reply, 0)
      const type = syncProtocol.readSyncMessage(d, reply, doc, 'server')
      if (encoding.length(reply) > 1) socket.send(encoding.toUint8Array(reply))
      if (type === syncProtocol.messageYjsSyncStep2) {
        clearTimeout(timer)
        resolve()
      }
    }
    socket.onclose = (event) => reject(new Error(`${kind} ${id}: closed ${event.code} ${event.reason}`))
  })
  socket.onclose = null
  socket.close()
  return doc.getXmlFragment('prosemirror').toString()
}

async function sha256(response: Response) {
  if (!response.ok) return `HTTP ${response.status}`
  return createHash('sha256').update(new Uint8Array(await response.arrayBuffer())).digest('hex')
}

async function dump(base: string, statePath: string, outPath: string) {
  const s: State = JSON.parse(readFileSync(statePath, 'utf8'))
  const c = new Client(base)
  await c.login()
  const t = new Client(base, s.token)
  const w = `/api/v1/workspaces/${s.workspace}`
  const p = `/api/public/v1/workspaces/${s.workspace}`
  const out: Record<string, unknown> = {}
  const get = async (key: string, path: string, auth: 'cookie' | 'token' = 'cookie') => {
    const response = await (auth === 'token' ? t : c).raw('GET', path, { auth })
    const text = await response.text()
    out[key] = response.ok ? JSON.parse(text) : `HTTP ${response.status} ${text}`
  }

  await get('me', '/api/v1/auth/me')
  await get('workspaces', '/api/v1/workspaces')
  await get('members', `${w}/members`)
  await get('api_tokens', `${w}/api-tokens`)
  await get('statuses', `${w}/projects/${s.project}/statuses`)
  await get('public.projects', `${p}/projects`, 'token')
  await get('public.tasks', `${p}/tasks?project_id=${s.project}`, 'token')
  for (const id of s.tasks) {
    await get(`task.${id}`, `${w}/tasks/${id}`)
    await get(`public.task.${id}`, `${p}/tasks/${id}`, 'token')
    await get(`task.${id}.comments`, `${w}/tasks/${id}/comments`)
    await get(`task.${id}.attachments`, `${w}/tasks/${id}/attachments`)
  }
  await get('pages', `${w}/pages`)
  await get('page', `${w}/pages/${s.page}`)
  await get('public.doc', `${p}/docs/${s.page}`, 'token')
  await get('public.doc.comments', `${p}/docs/${s.page}/comments`, 'token')
  await get('public.database', `${p}/docs/${s.database}/database`, 'token')
  out['public.database.rows'] = await t.json('POST', `${p}/docs/${s.database}/database/query`, { json: {}, auth: 'token' }).catch((e) => `ERROR ${e.message}`)
  await get('chat.conversations', `${w}/chat/conversations`)
  await get('chat.messages', `${w}/chat/conversations/${s.conversation}/messages`)
  await get('public.chat.messages', `${p}/chat/conversations/${s.conversation}/messages`, 'token')
  if (s.mailbox) await get('mail.mailbox', `${w}/mail/mailboxes/${s.mailbox}`)

  out['file.task_attachment'] = await sha256(await c.raw('GET', `${w}/tasks/${s.tasks[0]}/attachments/${s.attachment}/download`))
  out['file.task_attachment.public'] = await sha256(await t.raw('GET', `${p}/tasks/${s.tasks[0]}/attachments/${s.attachment}/download`, { auth: 'token' }))
  out['file.page_file.public'] = await sha256(await t.raw('GET', `${p}/docs/${s.page}/files/${s.pageFile}`, { auth: 'token' }))

  const backups = await c.json<any>('GET', '/api/v1/admin/backups').catch((e) => `ERROR ${e.message}`)
  const list: any[] = backups?.items ?? []
  out['backup.seeded'] = list.find((b) => b.id === s.backup) ?? `missing ${s.backup}: ${JSON.stringify(backups).slice(0, 300)}`

  const page = out.page as any
  out['collab.page'] = await collab(c, s.workspace, 'page', s.page, page.collab_epoch).catch((e) => `ERROR ${e.message}`)
  for (const id of s.tasks) {
    const task = out[`task.${id}`] as any
    out[`collab.task.${id}`] = await collab(c, s.workspace, 'task', id, task.collab_epoch).catch((e) => `ERROR ${e.message}`)
  }
  writeFileSync(outPath, JSON.stringify(out, null, 2) + '\n')
  // A read that failed on both servers would compare equal: a dump with a failed read fails.
  const failed = Object.entries(out).filter(([, v]) => typeof v === 'string' && /^(HTTP \d|ERROR |missing )/.test(v))
  for (const [key, value] of failed) console.error(`${key}: ${(value as string).slice(0, 300)}`)
  console.log(`dumped ${Object.keys(out).length} reads to ${outPath}, ${failed.length} failed`)
  if (failed.length) process.exit(1)
}

// Values that change on every read of the same server: each dump uses the API token.
const VOLATILE = [/^api_tokens\.\d+\.last_used_at$/]

// A full restore gives every collab document a new epoch (rotate_collab_epochs in crates/platform/src/backup.rs),
// so open editors drop their local state. After a restore these fields must differ; everything else must not.
const EPOCH = /\.collab_epoch$/

// Every leaf path whose value differs between two dumps, except VOLATILE ones.
function differences(a: unknown, b: unknown, restored: boolean, path = ''): string[] {
  if (VOLATILE.some((pattern) => pattern.test(path))) return []
  if (a !== null && b !== null && typeof a === 'object' && typeof b === 'object') {
    const keys = new Set([...Object.keys(a as object), ...Object.keys(b as object)])
    return [...keys].flatMap((key) => differences((a as any)[key], (b as any)[key], restored, path ? `${path}.${key}` : key))
  }
  const same = JSON.stringify(a) === JSON.stringify(b)
  if (restored && EPOCH.test(path)) return same ? [`${path}: not rotated by the restore (${JSON.stringify(a)})`] : []
  return same ? [] : [`${path}: ${JSON.stringify(a)?.slice(0, 200)} -> ${JSON.stringify(b)?.slice(0, 200)}`]
}

function compare(aPath: string, bPath: string, restored: boolean) {
  const diff = differences(JSON.parse(readFileSync(aPath, 'utf8')), JSON.parse(readFileSync(bPath, 'utf8')), restored)
  for (const line of diff) console.log(line)
  console.log(`${diff.length} differences between ${aPath} and ${bPath}${restored ? ' (epochs rotated by a restore)' : ''}`)
  process.exit(diff.length ? 1 : 0)
}

const [command, ...args] = process.argv.slice(2)
if (command === 'seed') await seed(args[0]!, args[1]!, args[2]!)
else if (command === 'dump') await dump(args[0]!, args[1]!, args[2]!)
else if (command === 'compare') compare(args[0]!, args[1]!, args[2] === '--restored')
else {
  console.error('usage: go-upgrade-test.ts seed <base> <setup-token> <state> | dump <base> <state> <out> | compare <a> <b> [--restored]')
  process.exit(2)
}
