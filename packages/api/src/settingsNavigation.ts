/** Group only the pages that passed the client's permission and feature checks. */
const workspaceCategories = [
  { section: 'Workspace', label: 'General', paths: ['', 'custom-pages'] },
  { section: 'Workspace', label: 'Members & roles', paths: ['members', 'roles'] },
  { section: 'Workspace', label: 'Billing', paths: ['billing'] },
  { section: 'Features', label: 'Tasks', paths: ['task-fields'] },
  { section: 'Features', label: 'Chat', paths: ['emoji', 'stickers', 'reports'] },
  {
    section: 'Features',
    label: 'Mail',
    paths: ['mail/domains', 'mail/providers', 'mail/mailboxes', 'mail/labels', 'mail/sending', 'mail/suppressions', 'mail/failed', 'mail/me'],
  },
  { section: 'Features', label: 'Integrations', paths: ['github', 'agents', 'api', 'tokens', 'webhooks'] },
  { section: 'Advanced', label: 'Data management', paths: ['import', 'export', 'file-storage'] },
  { section: 'Advanced', label: 'Danger zone', paths: ['danger-zone'] },
]

// Native keeps both kinds of limits on one screen and serves the mail server at /mail.
const adminCategories = [
  { section: 'Instance', label: 'General', paths: [''] },
  { section: 'Instance', label: 'Users & access', paths: ['users', 'sign-in-providers'] },
  { section: 'Instance', label: 'Limits', paths: ['limits', 'limits/workspaces', 'limits/email'] },
  { section: 'Features', label: 'Chat', paths: ['chat'] },
  { section: 'Features', label: 'Mail', paths: ['mail', 'mail/server', 'mail/providers', 'email'] },
  { section: 'Operations', label: 'Storage & backups', paths: ['storage', 'backups'] },
  { section: 'Operations', label: 'Monitoring', paths: ['alerts', 'audit', 'jobs'] },
]

const keywords: Record<string, string> = {
  'sign-in-providers': 'login oauth sso',
  email: 'smtp',
  storage: 's3',
  'mail/providers': 'smtp',
  'mail/sending': 'smtp delivery',
  'mail/suppressions': 'delivery',
  'mail/failed': 'delivery errors',
  'mail/me': 'signature vacation',
  members: 'invite people',
  roles: 'permissions',
  agents: 'bot incoming webhook',
  webhooks: 'outgoing subscriptions',
  tokens: 'api key credentials',
  api: 'oauth clients',
  'file-storage': 's3',
  'danger-zone': 'delete transfer',
}

type Page = { label: string } & ({ href: string } | { to: string })
type SettingsCategory<T> = { link: T; label: string; pages: T[] }

export function settingsSections<T extends Page>(area: 'workspace' | 'admin', links: readonly T[], query = '') {
  const categories = area === 'admin' ? adminCategories : workspaceCategories
  const available = new Map<string, T>()
  for (const link of links) {
    const path = 'href' in link ? link.href : link.to
    const root = area === 'workspace' ? '/settings' : 'href' in link ? '/settings/admin' : '/admin'
    if (path === root || path.startsWith(root + '/')) available.set(path.slice(root.length + 1), link)
  }
  const terms = query.toLowerCase().trim().split(/\s+/).filter(Boolean)
  const groups = new Map<string, SettingsCategory<T>[]>()
  for (const { section, label, paths } of categories) {
    const pages = paths.flatMap((path) => {
      const page = available.get(path)
      if (!page) return []
      const text = [label, page.label, keywords[path]].join(' ').toLowerCase()
      return terms.every((term) => text.includes(term)) ? [page] : []
    })
    const first = pages[0]
    if (!first) continue
    const heading = terms.length ? label : section
    const items = groups.get(heading) ?? []
    if (terms.length) {
      for (const page of pages) items.push({ link: page, label: page.label, pages: [page] })
    } else {
      items.push({ link: first, label: label === 'Members & roles' && pages.length === 1 ? first.label : label, pages })
    }
    groups.set(heading, items)
  }
  return Array.from(groups, ([label, items]) => ({ label, items }))
}

export function matchesSettingsPage(pathname: string, path: string) {
  if (path === '/settings' || path === '/admin' || path === '/settings/admin') {
    const current = pathname.replace(/\/$/, '')
    return current === path || current === path + '/general'
  }
  if (path === '/settings/admin/mail') return pathname === path
  return pathname === path || pathname.startsWith(path + '/')
}
