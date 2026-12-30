import { useContext, type ComponentType } from 'react'
import { ArchiveBox, Flag, Message as MessageSquare, UserBlock, Brush, Card, Chart, ClipboardText, CloudConnection, Cpu, SecurityUser, Driver, Key, Keyboard, Link2, Lock, Login, Notification as Bell, Setting2 as Settings, ShieldTick as ShieldCheck, SmileCircle, Sms as Mail, Sticker, Danger as TriangleAlert, DocumentDownload, Import, User, People as Users, Global, Routing, DirectInbox, Tag, SmsTracking, Send2, ShieldCross, UserTag, TaskSquare, Monitor, Call, Microphone2 } from 'reicon-react'
import type { Permission } from '@orbit/api/generated/types.gen'
import { RobotIcon } from '@/components/common/icons/RobotIcon'
import { WorkspaceContext } from '@/features/workspaces/workspaceContext'
import { useBillingEnabled } from '@/features/workspaces/billing'
import { useMailEnabled } from '@/features/mail/enabled'
import { useCallsEnabled } from '@/features/calls/enabled'
import { guestMayOpen } from '@/app/shell/productNavigation'

export interface SettingsNavItem {
  to: string
  label: string
  icon: ComponentType<{ className?: string }>
  end?: boolean
  /** Shown only to roles that hold this permission. */
  permission?: Permission
  alternatePermission?: Permission
  /** Shown only in Orbit Cloud (billing on). */
  cloud?: boolean
  /** Shown only while Mail is on for the server. */
  mail?: boolean
  /** Shown only while calls are on for the server. */
  calls?: boolean
  /** The feature is in beta: a Beta mark shows after the label. */
  beta?: boolean
}

export interface SettingsNavSection {
  label: string
  items: SettingsNavItem[]
}

export type SettingsAreaName = 'settings' | 'profile' | 'admin'

interface SettingsArea {
  title: string
  icon: SettingsNavItem['icon']
  sections: SettingsNavSection[]
}

const AREAS: Record<SettingsAreaName, SettingsArea> = {
  /** The workspace's settings. */
  settings: {
    title: 'Settings',
    icon: Settings,
    sections: [
      {
        label: 'Workspace',
        items: [
          { to: '/settings', label: 'General', icon: Settings, end: true },
          { to: '/settings/members', label: 'Members', icon: Users },
          { to: '/settings/roles', label: 'Roles', icon: UserTag, permission: 'roles.manage' },
          { to: '/settings/billing', label: 'Billing', icon: Card, cloud: true },
        ],
      },
      {
        label: 'Tasks',
        items: [{ to: '/settings/task-fields', label: 'Task fields', icon: TaskSquare }],
      },
      {
        label: 'Chat',
        items: [
          { to: '/settings/emoji', label: 'Emoji', icon: SmileCircle, permission: 'chat.manage' },
          { to: '/settings/stickers', label: 'Stickers', icon: Sticker, permission: 'chat.manage' },
          { to: '/settings/reports', label: 'Reports', icon: Flag, permission: 'chat.manage' },
        ],
      },
      {
        label: 'Mail',
        items: [
          { to: '/settings/mail/domains', label: 'Domains', icon: Global, permission: 'mail.manage', mail: true },
          { to: '/settings/mail/providers', label: 'Providers', icon: Routing, permission: 'mail.manage', mail: true },
          { to: '/settings/mail/mailboxes', label: 'Mailboxes', icon: DirectInbox, permission: 'mail.manage', mail: true },
          { to: '/settings/mail/labels', label: 'Mail labels', icon: Tag, permission: 'mail.manage', mail: true },
          { to: '/settings/mail/sending', label: 'Sending', icon: Send2, permission: 'mail.manage', mail: true },
          { to: '/settings/mail/suppressions', label: 'Suppressions', icon: ShieldCross, permission: 'mail.manage', mail: true },
          { to: '/settings/mail/failed', label: 'Failed messages', icon: SmsTracking, permission: 'mail.manage', mail: true },
          // every member's own: signatures, undo send, snippets, vacation reply
          { to: '/settings/mail/me', label: 'Mail preferences', icon: Mail, mail: true },
        ],
      },
      {
        label: 'Integrations',
        items: [
          { to: '/settings/file-storage', label: 'File storage', icon: CloudConnection },
          { to: '/settings/github', label: 'GitHub', icon: Link2 },
          // MCP setup, API tokens (every member but a guest may create a personal export token) and connected apps
          { to: '/settings/api', label: 'API & MCP', icon: Key },
          { to: '/settings/webhooks', label: 'Webhooks', icon: Global, permission: 'integrations.manage' },
          { to: '/settings/custom-pages', label: 'Custom pages', icon: Monitor, permission: 'workspace.update' },
        ],
      },
      {
        label: 'Advanced',
        items: [
          { to: '/settings/import', label: 'Import', icon: Import },
          { to: '/settings/export', label: 'Export', icon: DocumentDownload, permission: 'workspace.export', alternatePermission: 'workspace.export_personal' },
          { to: '/settings/danger-zone', label: 'Danger zone', icon: TriangleAlert, permission: 'workspace.delete' },
        ],
      },
    ],
  },
  /** What belongs to the signed-in person, in every workspace. */
  profile: {
    title: 'Account settings',
    icon: User,
    sections: [
      {
        label: 'Account',
        items: [
          { to: '/profile', label: 'Profile', icon: User, end: true },
          { to: '/profile/security', label: 'Security', icon: Lock },
          { to: '/profile/sessions', label: 'Sessions', icon: ShieldCheck },
          { to: '/profile/github', label: 'GitHub', icon: Link2 },
          { to: '/profile/blocked', label: 'Blocked people', icon: UserBlock },
        ],
      },
      {
        label: 'Preferences',
        items: [
          { to: '/profile/appearance', label: 'Appearance', icon: Brush },
          { to: '/profile/notifications', label: 'Notifications', icon: Bell },
          { to: '/profile/voice-video', label: 'Voice & video', icon: Microphone2, calls: true, beta: true },
          { to: '/profile/shortcuts', label: 'Keyboard shortcuts', icon: Keyboard },
        ],
      },
      {
        label: 'Advanced',
        items: [
          { to: '/profile/agentic', label: 'Agentic', icon: RobotIcon },
          { to: '/profile/storage', label: 'Storage', icon: Driver },
        ],
      },
    ],
  },
  /** What belongs to the whole Orbit instance. Only the root user (the account created at setup) sees it. */
  admin: {
    title: 'Admin',
    icon: SecurityUser,
    sections: [
      {
        label: 'Instance',
        items: [
          { to: '/admin', label: 'General', icon: Settings, end: true },
          { to: '/admin/alerts', label: 'Alerts', icon: TriangleAlert },
          { to: '/admin/users', label: 'Users', icon: Users },
          { to: '/admin/sign-in-providers', label: 'Sign-in providers', icon: Login },
          { to: '/admin/limits', label: 'Limits', icon: Chart },
        ],
      },
      {
        // the Mail app's server settings, and the SMTP server of Orbit's own messages
        label: 'Mail',
        items: [
          { to: '/admin/chat', label: 'Chat', icon: MessageSquare },
          { to: '/admin/mail/server', label: 'Server', icon: DirectInbox },
          { to: '/admin/mail/providers', label: 'Providers', icon: Routing },
          { to: '/admin/email', label: 'System email', icon: Mail },
        ],
      },
      {
        label: 'Data',
        items: [
          { to: '/admin/storage', label: 'Storage', icon: CloudConnection },
          { to: '/admin/calls', label: 'Calls', icon: Call, beta: true },
          { to: '/admin/backups', label: 'Backups', icon: ArchiveBox },
        ],
      },
      {
        label: 'Monitoring',
        items: [
          { to: '/admin/audit', label: 'Audit log', icon: ClipboardText },
          { to: '/admin/jobs', label: 'Background jobs', icon: Cpu },
        ],
      },
    ],
  },
}

/**
 * Where a link opens on a phone. There the area's root (`/settings`) is its menu, so the root page (`end`) has its
 * own path below it.
 */
export const phonePath = (item: SettingsNavItem) => (item.end ? `${item.to}/general` : item.to)

const under = (pathname: string, root: string) => pathname === root || pathname.startsWith(`${root}/`)

/** Admin → Limits has its own sidebar menu: one page for each kind of limit. */
export const ADMIN_LIMITS_ITEMS: SettingsNavItem[] = [
  { to: '/admin/limits/workspaces', label: 'Workspaces', icon: Users },
  { to: '/admin/limits/email', label: 'Email', icon: Mail, mail: true },
]

/** The path opens a page of Admin → Limits. */
export const isAdminLimitsPath = (pathname: string) => under(pathname, '/admin/limits')

/** The Limits pages this server has: Email only while Mail is on. */
export function useAdminLimitsItems(): SettingsNavItem[] {
  const mail = useMailEnabled()
  return ADMIN_LIMITS_ITEMS.filter((item) => !item.mail || mail)
}

/** The settings area a route belongs to; the sidebar shows that area's links instead of the app links. */
export function settingsAreaOf(pathname: string): SettingsAreaName | null {
  if (under(pathname, '/settings')) return 'settings'
  if (under(pathname, '/profile')) return 'profile'
  if (under(pathname, '/admin')) return 'admin'
  return null
}

/** An area's title, icon and the links this person may open. */
/** `profileOnly`: just the Profile page, all that someone with no workspace who is not an operator may open. */
export function useSettingsArea(name: SettingsAreaName, profileOnly = false): SettingsArea {
  const workspace = useContext(WorkspaceContext)?.workspace
  const permissions = workspace?.permissions ?? []
  // a guest sees only the pages it may open (`guestMayOpen`)
  const guest = workspace?.role === 'guest'
  const cloud = useBillingEnabled()
  const mail = useMailEnabled()
  const calls = useCallsEnabled()
  const area = AREAS[name]
  const sections = area.sections
    .map((section) => ({
      ...section,
      items: section.items.filter((item) => (!item.permission || permissions.includes(item.permission) || (item.alternatePermission && permissions.includes(item.alternatePermission))) && (!item.cloud || cloud) && (!item.mail || mail) && (!item.calls || calls) && (!profileOnly || item.to === '/profile') && (!guest || guestMayOpen(item.to))),
    }))
    .filter((section) => section.items.length > 0)
  return { ...area, sections }
}
