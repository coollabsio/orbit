import { expect, test } from 'bun:test'
import { matchesSettingsPage, settingsSections } from './settingsNavigation'

const pages = [
  { to: '/settings', label: 'General' },
  { to: '/settings/mail/me', label: 'Mail preferences' },
  { to: '/settings/api', label: 'API & MCP' },
  { to: '/settings/tokens', label: 'Tokens' },
  { to: '/settings/import', label: 'Import' },
]

test('category links and search use only available pages', () => {
  const links = settingsSections('workspace', pages).flatMap((group) => group.items)
  expect(links.map((link) => link.link.to)).toEqual(['/settings', '/settings/mail/me', '/settings/api', '/settings/import'])
  expect(links[2]?.pages).toEqual(pages.slice(2, 4))
  expect(settingsSections('workspace', pages, 'SMTP')).toEqual([])
  expect(settingsSections('workspace', pages, 'api key')[0]?.items[0]?.link.to).toBe('/settings/tokens')
  expect(settingsSections('workspace', [{ href: '/settings/mail/providers', label: 'Providers' }], ' SMTP ')[0]?.items[0]?.link.href).toBe(
    '/settings/mail/providers',
  )
})

test('the phone landing page and nested imports match only their own tabs', () => {
  expect(matchesSettingsPage('/settings/general', '/settings')).toBeTrue()
  expect(matchesSettingsPage('/settings/import/orbit/123', '/settings/import')).toBeTrue()
  expect(matchesSettingsPage('/settings/import/orbit/123', '/settings')).toBeFalse()
  expect(matchesSettingsPage('/settings/github-account', '/settings/github')).toBeFalse()
})

test('Admin search keeps web and native routes separate and only includes available limits', () => {
  const web = [{ to: '/admin/limits/workspaces', label: 'Workspaces' }, { to: '/admin/email', label: 'System email' }]
  expect(settingsSections('admin', web, 'limits email')).toEqual([])
  expect(settingsSections('admin', web, 'SMTP')[0]?.items[0]?.link).toBe(web[1])
  const native = [
    { href: '/settings/admin/mail', label: 'Server' },
    { href: '/settings/admin/mail/providers', label: 'Providers' },
    { href: '/settings/admin/limits', label: 'Limits' },
  ]
  expect(settingsSections('admin', native).flatMap((group) => group.items.map((item) => item.pages))).toEqual([[native[2]], native.slice(0, 2)])
  expect(settingsSections('admin', [])).toEqual([])
})

test('Admin root and native Mail server do not select sibling pages', () => {
  expect(matchesSettingsPage('/admin/general', '/admin')).toBeTrue()
  expect(matchesSettingsPage('/admin/jobs', '/admin')).toBeFalse()
  expect(matchesSettingsPage('/settings/admin/users', '/settings/admin')).toBeFalse()
  expect(matchesSettingsPage('/settings/admin/mail/providers', '/settings/admin/mail')).toBeFalse()
})
