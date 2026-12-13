import { useContext, useLayoutEffect, useMemo, useRef, useState, type KeyboardEvent } from 'react'
import { useQueries, useQueryClient } from '@tanstack/react-query'
import { useLocation, useNavigate } from 'react-router'
import { toast } from 'sonner'
import { cn } from 'cn'
import { useAppSidebarTheme } from '@/lib/customTheme'
import { CloseCircle, DocumentText as FileText, Search4 as SearchIcon, Filter, Home2 as Home, Message as MessageSquare, Notification as Bell, People as Users, Setting2 as Settings, ShieldTick as ShieldCheck, Sms as Mail, TaskSquare as SquareCheck, Trash as Trash2 } from 'reicon-react'
import type { IconComponent as LucideIcon } from 'reicon-react'
import type { SearchItem, SearchResults, SearchSection, Suggestion } from '@orbit/api/generated/types.gen'
import { RobotIcon } from '@/components/common/icons/RobotIcon'
import {
  Command,
  CommandDialog,
  CommandEmpty,
  CommandGroup,
  CommandInput,
  CommandItem,
  CommandList,
  CommandShortcut,
} from '@/components/ui/command'
import { Kbd } from '@/components/ui/kbd'
import { ChatContext } from '@/features/chat/api/chatContext'
import { chatKeys } from '@/features/chat/api/keys'
import type { Conversation } from '@/features/chat/api/types'
import { conversationPath } from '@/features/chat/chatRoutes'
import { dmErrorMessage } from '@/features/chat/components/dialogs/channelLib'
import { useTeamspaces } from '@/features/docs/api/teamspaces'
import { useMailEnabled } from '@/features/mail/enabled'
import { useRecentItems, useUnifiedSearch } from '@/features/search/api'
import { itemKey, itemPath, itemSection, rowHasDetail } from '@/features/search/items'
import { SCOPES, SCOPE_LABEL, nextScope, scopeHint, takeScope, targetHint, targetQuery, type ScopeTarget, type SearchScope } from '@orbit/api/searchScopes'
import { SearchPreview } from '@/features/search/SearchPreview'
import { SearchResultRow, type RowContext } from '@/features/search/SearchResultRow'
import { statusesQuery, useProjects } from '@/features/tasks/api/projects'
import type { TaskStatusDef } from '@/features/tasks/api/models'
import { useMembers } from '@/features/workspaces/api'
import { useIsGuest } from '@/features/workspaces/permissions'
import { useWorkspace } from '@/features/workspaces/workspaceContext'
import { useDebouncedValue } from '@/lib/useDebouncedValue'
import type { CommandId, Group } from '@/shortcuts/commands'
import { ShortcutKeys } from '@/shortcuts/Shortcut'
import { useAvailableCommands, useBindings, useRunCommand } from '@/shortcuts/useCommand'
import { chatEnabled, docsHidden } from './productNavigation'
import { namesDestination, paletteArea, sectionOrder, type PaletteArea, type PaletteSection } from './paletteOrder'

const COMMAND_ICON: Record<Group, LucideIcon> = { General: Settings, Navigation: Home, List: SquareCheck, Task: SquareCheck, 'Pull requests': FileText, Docs: FileText, Chat: MessageSquare, Mail }

/** A destination or a command: the entries the palette has without searching. */
interface CommandEntry {
  id: string
  icon: LucideIcon
  title: string
  meta: string
  /** Where the entry goes; a command entry runs its command instead. */
  to?: string
  /** The command behind the entry: its keys show in place of the meta hint. */
  command?: CommandId
  /** Runs the command, after the palette has closed. */
  run?: boolean
  keywords: string
  /** The part of the app a navigation entry belongs to: in that part, its entries lead the empty palette. */
  area?: PaletteArea
}

/** One local entry: navigation and commands show their keys. */
function PaletteItem({ entry, onSelect }: { entry: CommandEntry; onSelect: () => void }) {
  const bindings = useBindings()
  const keys = entry.command ? bindings[entry.command] : null
  return (
    <CommandItem value={entry.id} data-kind="command" className="h-10 gap-2.5 px-2.5 text-[0.8125rem]" onSelect={onSelect}>
      <entry.icon className="size-4 shrink-0 text-muted-foreground/70" />
      <span className="min-w-0 flex-1 truncate">{entry.title}</span>
      <CommandShortcut className="max-w-[35%] truncate text-[0.6875rem] tracking-normal whitespace-nowrap text-muted-foreground/70">
        {entry.command && keys ? <ShortcutKeys keys={keys} /> : entry.meta}
      </CommandShortcut>
    </CommandItem>
  )
}

/** Every group: headings line up with the rows' glyphs and leave room above them, so sections read apart. */
const GROUP = 'p-0 **:[[cmdk-group-heading]]:px-2.5 **:[[cmdk-group-heading]]:pt-3 **:[[cmdk-group-heading]]:pb-1 **:[[cmdk-group-heading]]:text-[0.6875rem] first:**:[[cmdk-group-heading]]:pt-1.5'
const SECTION_HEADING: Record<PaletteSection, string> = { tasks: 'Tasks', docs: 'Docs', chat: 'Chat', mail: 'Mail', people: 'People', navigation: 'Navigation' }
/** Destinations shown while searching. */
const NAVIGATION_LIMIT = 6
/** Recent items the palette shows before typing; in a tab, of that kind. */
const RECENT_LIMIT = 6
const RECENT_SCOPED = 10
/** Where the preview choice is kept on this device. */
const PREVIEW_KEY = 'orbit.palette.preview'

function readPreviewChoice(): boolean {
  try {
    const stored = window.localStorage.getItem(PREVIEW_KEY)
    if (stored !== null) return stored === '1'
  } catch {
    // storage may be blocked: the default applies
  }
  return typeof window.matchMedia === 'function' && window.matchMedia('(min-width: 1024px)').matches
}

function savePreviewChoice(open: boolean) {
  try {
    window.localStorage.setItem(PREVIEW_KEY, open ? '1' : '0')
  } catch {
    // a choice that cannot be kept lasts until the palette closes
  }
}

/** Statuses of the projects of the task results, for their icons; loaded once and then reused. */
function useStatuses(workspaceId: string, results: SearchResults | undefined): Map<string, TaskStatusDef> {
  const projectIds = useMemo(() => {
    const ids = new Set<string>()
    for (const item of [...(results?.top ?? []), ...(results?.sections.flatMap((section) => section.items) ?? [])]) {
      if (item.kind === 'task') ids.add(item.project_id)
    }
    return [...ids]
  }, [results])
  const lists = useQueries({ queries: projectIds.map((id) => ({ ...statusesQuery(workspaceId, id), staleTime: 60_000 })) })
  return useMemo(() => new Map(lists.flatMap((list) => list.data ?? []).map((status) => [status.id, status])), [lists])
}

export function CommandPalette({ onClose }: { onClose: () => void }) {
  const theme = useAppSidebarTheme()
  const { workspace } = useWorkspace()
  const navigate = useNavigate()
  const location = useLocation()
  // the part of the app in view: its results lead
  const here = paletteArea(location.pathname)
  const guest = useIsGuest()
  const mailEnabled = useMailEnabled()
  const chat = useContext(ChatContext)

  // The tabs this member has: a guest has chat only; mail and docs follow the product switches.
  const available = useMemo(
    () => SCOPES.filter((scope) => {
      if (guest) return scope === 'chat' && chatEnabled
      if (scope === 'mail') return mailEnabled
      if (scope === 'docs') return !docsHidden
      if (scope === 'chat') return chatEnabled
      return true
    }),
    [guest, mailEnabled],
  )

  const [query, setQuery] = useState('')
  const [scope, setScope] = useState<SearchScope | null>(null)
  // A tab narrowed to one channel or project (`#general` ⇥): its filter goes with the query.
  const [target, setTarget] = useState<ScopeTarget | null>(null)
  // The words a chip was made from, so Backspace can give them back.
  const [scopeText, setScopeText] = useState('')
  // A `chat:` the user turned back into text: it stays text while the input starts with it.
  const [keptText, setKeptText] = useState<string | null>(null)
  const [selected, setSelected] = useState('')
  const [previewOpen, setPreviewOpen] = useState(readPreviewChoice)
  // A direct message being opened: a second ↵ waits for it.
  const [openingDm, setOpeningDm] = useState(false)
  const inputRef = useRef<HTMLInputElement>(null)
  const listRef = useRef<HTMLDivElement>(null)

  // The search waits for typing to pause and keeps its last results until the new ones arrive, so the list changes
  // once per search instead of flickering on each key.
  const debouncedQuery = useDebouncedValue(query, 150)
  const search = useUnifiedSearch(workspace.id, targetQuery(target, debouncedQuery), scope, target?.token ?? null)
  const searching = query.trim().length > 0 || target !== null
  const found = searching ? search.data : undefined
  // with Docs hidden, the server still searches pages in All: they leave Top results and their section here
  const results = useMemo(
    () => (found && docsHidden
      ? { ...found, top: found.top.filter((item) => itemSection(item) !== 'docs'), sections: found.sections.filter((section) => section.kind !== 'docs') }
      : found),
    [found],
  )
  const hint = scope ? null : scopeHint(query, available)

  const members = useMembers(workspace.id).data ?? []
  // The conversations of the chat sidebar, from the cache the shell keeps current (empty when chat is off).
  const queryClient = useQueryClient()
  const conversations = (chatEnabled ? queryClient.getQueryData<Conversation[]>(chatKeys.conversations(workspace.id)) : undefined) ?? NO_CONVERSATIONS
  const projects = useProjects(workspace.id, !guest).data
  const targetHinted = scope || hint ? null : targetHint(query, available, conversations.filter((conversation) => conversation.kind !== 'dm'), projects ?? [])
  // Filters the words may mean ("from sam", "last week"): offered, never applied until taken. Only while the results
  // are for what is typed, as their ranges point into that text.
  const suggestions = !search.isPlaceholderData && debouncedQuery === query ? results?.suggestions ?? [] : []
  // What the user opened last, of every kind; in a tab, that kind only.
  const recentItems = useRecentItems(workspace.id)
  const recent = useMemo(
    () => (recentItems.data ?? [])
      .filter((item) => !(docsHidden && item.kind === 'page') && (!scope || itemSection(item) === scope))
      .slice(0, scope ? RECENT_SCOPED : RECENT_LIMIT),
    [recentItems.data, scope],
  )
  const recentCount = recent.length
  const teamspaces = useTeamspaces(workspace.id, !guest && (searching || recent.some((item) => item.kind === 'page')))
  const statuses = useStatuses(workspace.id, results)
  const context: RowContext = { members, conversations, teamspaces: teamspaces.data, statuses }

  const navigation = useMemo<CommandEntry[]>(() => {
    const go = (entry: Omit<CommandEntry, 'meta'>): CommandEntry => ({ ...entry, meta: 'Navigation' })
    const entries: CommandEntry[] = [
      go({ id: 'nav_home', icon: Home, title: 'Go to Home', to: '/', keywords: 'home' }),
      go({ id: 'nav_tasks', icon: SquareCheck, title: 'Go to Tasks', to: '/tasks', command: 'nav.tasks', keywords: 'tasks all', area: 'tasks' }),
      go({ id: 'nav_docs', icon: FileText, title: 'Go to Docs', to: '/docs', command: 'nav.docs', keywords: 'docs pages wiki documents', area: 'docs' }),
      ...(mailEnabled ? [go({ id: 'nav_mail', icon: Mail, title: 'Go to Mail', to: '/mail', command: 'nav.mail', keywords: 'mail email inbox messages', area: 'mail' })] : []),
      ...(chatEnabled ? [go({ id: 'nav_chat', icon: MessageSquare, title: 'Go to Chat', to: '/chat', command: 'nav.chat', keywords: 'chat messages channels', area: 'chat' })] : []),
      go({ id: 'nav_inbox', icon: Bell, title: 'Go to Activity', to: '/activity', command: 'nav.inbox', keywords: 'activity notifications mentions inbox' }),
      go({ id: 'nav_profile', icon: Users, title: 'Go to Profile', to: '/profile', command: 'nav.profile', keywords: 'profile account password name' }),
      go({ id: 'nav_settings', icon: Settings, title: 'Go to Settings', to: '/settings', command: 'nav.settings', keywords: 'settings preferences' }),
      go({ id: 'nav_members', icon: Users, title: 'Go to Members', to: '/settings/members', keywords: 'members invitations people' }),
      go({ id: 'nav_sessions', icon: ShieldCheck, title: 'Go to Sessions', to: '/profile/sessions', keywords: 'sessions devices' }),
      go({ id: 'nav_agentic', icon: RobotIcon, title: 'Go to Agentic', to: '/profile/agentic', keywords: 'agentic mcp ai claude codex grok connected apps' }),
      go({ id: 'nav_notifications', icon: Settings, title: 'Go to Notification settings', to: '/profile/notifications', keywords: 'notifications push sounds alerts' }),
      go({ id: 'nav_trash', icon: Trash2, title: 'Go to Task trash', to: '/tasks-trash', command: 'nav.trash', keywords: 'trash deleted tasks', area: 'tasks' }),
      go({ id: 'nav_page_trash', icon: Trash2, title: 'Go to Page trash', to: '/docs/trash', keywords: 'trash deleted pages docs', area: 'docs' }),
      go({ id: 'nav_mine', icon: SquareCheck, title: 'Go to My tasks', to: '/tasks?view=mine', command: 'nav.mine', keywords: 'my tasks assigned', area: 'tasks' }),
      go({ id: 'nav_week', icon: SquareCheck, title: 'Go to Current week', to: '/tasks?view=current_week', command: 'nav.week', keywords: 'current week due', area: 'tasks' }),
      go({ id: 'nav_overdue', icon: SquareCheck, title: 'Go to Overdue', to: '/tasks?view=overdue', command: 'nav.overdue', keywords: 'overdue late', area: 'tasks' }),
      go({ id: 'nav_views', icon: SquareCheck, title: 'Go to Views', to: '/views', command: 'nav.views', keywords: 'views saved filters', area: 'tasks' }),
      go({ id: 'nav_appearance', icon: Settings, title: 'Go to Appearance', to: '/profile/appearance', keywords: 'appearance theme dark light system custom colors flat 3d floating navigation style' }),
      go({ id: 'nav_shortcuts', icon: Settings, title: 'Go to Keyboard shortcuts', to: '/profile/shortcuts', keywords: 'keyboard shortcuts keys hotkeys customize' }),
    ]
    return docsHidden ? entries.filter((entry) => !entry.to?.startsWith('/docs')) : entries
  }, [mailEnabled])

  const matches = (entry: CommandEntry) => `${entry.title} ${entry.keywords}`.toLowerCase().includes(query.trim().toLowerCase())

  // what can act now, read once when the palette opens: a task command needs the task the pointer was on
  const availableCommands = useAvailableCommands()
  const [commands] = useState<CommandEntry[]>(() => availableCommands()
    // not the keys that only move the focus or the selection: they mean nothing as a menu entry
    .filter((command) => !command.fixed && !command.repeat && command.group !== 'Navigation' && !command.id.startsWith('list.') && command.id !== 'palette.open' && command.id !== 'search.open')
    // the commands for the task come before those of the page
    .sort((a, b) => Number(b.group === 'Task') - Number(a.group === 'Task'))
    .map((command) => ({ id: `command_${command.id}`, icon: COMMAND_ICON[command.group], title: command.title, meta: command.group, command: command.id as CommandId, run: true, keywords: command.group })))
  const runCommand = useRunCommand()
  /** Commands for the task or the page in view come before everything; the general ones go last. */
  const contextual = scope ? [] : commands.filter((entry) => entry.meta !== 'General' && matches(entry))
  const general = scope ? [] : commands.filter((entry) => entry.meta === 'General' && matches(entry))

  // Search results by key, for the preview and ⌘↵.
  const itemsByKey = useMemo(() => {
    const map = new Map<string, SearchItem>()
    for (const item of results?.top ?? []) map.set(itemKey(item), item)
    for (const section of results?.sections ?? []) for (const item of section.items) map.set(itemKey(item), item)
    if (!searching) for (const item of recent) map.set(itemKey(item), item)
    return map
  }, [results, recent, searching])

  const openEntry = (entry: CommandEntry) => {
    onClose()
    if (entry.run && entry.command) runCommand(entry.command)
    else if (entry.to) navigate(entry.to)
  }

  const openItem = (item: SearchItem, newTab = false) => {
    if (item.kind === 'person') {
      // a person: their direct message
      const client = chat?.client
      if (!client || !chatEnabled || openingDm) return
      setOpeningDm(true)
      // the palette stays open until the conversation exists, so a failure can be tried again
      client.openDm([item.id]).then(
        (conversation) => {
          onClose()
          navigate(conversationPath(conversation.id))
        },
        (error: unknown) => {
          setOpeningDm(false)
          toast.error(dmErrorMessage(error, `Could not open the conversation with ${item.display_name}. Try again.`))
        },
      )
      return
    }
    const path = itemPath(item, location)
    if (!path) return
    onClose()
    if (newTab || /^https?:/.test(path)) window.open(path, '_blank', 'noopener')
    else navigate(path)
  }

  /** The feature's own search with the same words (⌘⇧↵): Mail has one that takes a query. */
  const openInFeature = () => {
    const words = query.trim()
    if (scope === 'mail' && words) {
      onClose()
      navigate(`/mail/search?q=${encodeURIComponent(words)}`)
    }
  }

  const takeChip = (next: SearchScope, text: string, rest: string, narrowed: ScopeTarget | null = null) => {
    setScope(next)
    setTarget(narrowed)
    setScopeText(text)
    setQuery(rest)
    setSelected('')
  }

  const chooseScope = (next: SearchScope | null) => {
    setScope(next)
    setTarget(null)
    setScopeText('')
    setSelected('')
  }

  /** Puts the filter word in place of the phrase it was offered for; the search then applies it. */
  const takeSuggestion = (suggestion: Suggestion) => {
    // the ranges count from the start of what was sent: the trimmed text, after a tab's filter
    const offset = query.length - query.trimStart().length - (target ? target.token.length + 1 : 0)
    const start = suggestion.replace.start + offset
    const end = suggestion.replace.end + offset
    if (start < 0 || end > query.length) return
    const after = query.slice(end)
    setQuery(`${query.slice(0, start)}${suggestion.token}${after.startsWith(' ') ? '' : ' '}${after}`)
    setSelected('')
    inputRef.current?.focus()
  }

  const change = (value: string) => {
    if (!scope) {
      const taken = takeScope(value, available)
      const text = taken ? value.slice(0, value.length - taken.rest.length) : ''
      if (taken && !(keptText && value.toLowerCase().startsWith(keptText))) {
        takeChip(taken.scope, text, taken.rest)
        return
      }
    }
    if (keptText && !value.toLowerCase().startsWith(keptText)) setKeptText(null)
    setQuery(value)
  }

  const keyDown = (event: KeyboardEvent<HTMLDivElement>) => {
    const mod = event.metaKey || event.ctrlKey
    if (event.key === 'Tab' && !mod && !event.altKey) {
      event.preventDefault()
      if (hint && !event.shiftKey) takeChip(hint, query, '')
      else if (targetHinted && !event.shiftKey) takeChip(targetHinted.scope, query, '', targetHinted)
      else chooseScope(nextScope(scope, available, event.shiftKey))
      return
    }
    if (event.key === 'Backspace' && scope && !mod) {
      const input = inputRef.current
      if (input && input.selectionStart === 0 && input.selectionEnd === 0) {
        event.preventDefault()
        // the chip becomes the text it was, and that text stays text
        setScope(null)
        setTarget(null)
        if (scopeText) {
          setKeptText(scopeText.toLowerCase())
          // a typed `mail:` joins the words as it was; a chip taken with Tab (`mail`, `#gen`) needs a space before them
          const joined = query === '' || /[:\s]$/.test(scopeText) || /^\s/.test(query)
          setQuery(`${scopeText}${joined ? '' : ' '}${query}`)
        }
        setScopeText('')
      }
      return
    }
    if (event.key === 'Enter' && mod && event.shiftKey) {
      event.preventDefault()
      openInFeature()
      return
    }
    if (event.key === 'Enter' && mod) {
      const item = itemsByKey.get(selected)
      if (item) {
        event.preventDefault()
        openItem(item, true)
      }
      return
    }
    if ((event.key === 'p' || event.key === 'P') && mod && event.shiftKey) {
      event.preventDefault()
      setPreviewOpen((open) => {
        savePreviewChoice(!open)
        return !open
      })
    }
  }


  const navigationShown = scope || !searching ? [] : navigation.filter(matches).sort((a, b) => Number(b.area === here) - Number(a.area === here)).slice(0, NAVIGATION_LIMIT)
  const navigationNamed = navigationShown.some((entry) => namesDestination(entry.title.replace(/^Go to /, ''), query.trim().toLowerCase()))
  const order = sectionOrder(here, query, navigationNamed)
  const serverSections = new Map<PaletteSection, SearchSection>((results?.sections ?? []).map((section) => [section.kind, section]))

  const resultItem = (item: SearchItem) => (
    <CommandItem
      key={itemKey(item)}
      value={itemKey(item)}
      data-kind={item.kind}
      className={cn('gap-2.5 px-2.5 text-[0.8125rem]', rowHasDetail(item) ? 'min-h-10 py-1.5' : 'h-10')}
      onSelect={() => openItem(item)}
    >
      <SearchResultRow item={item} context={context} />
    </CommandItem>
  )

  const entryGroup = (heading: string, entries: CommandEntry[], props: Record<string, string> = {}) =>
    entries.length > 0 ? (
      <CommandGroup key={heading} heading={heading} className={GROUP} {...props}>
        {entries.map((entry) => <PaletteItem key={entry.id} entry={entry} onSelect={() => openEntry(entry)} />)}
      </CommandGroup>
    ) : null

  const sectionGroup = (id: PaletteSection) => {
    if (id === 'navigation') return entryGroup('Navigation', navigationShown, { 'data-section': 'navigation' })
    const section = serverSections.get(id)
    if (!section || section.items.length === 0) return null
    // Top results hold some of the section's matches: they count as shown
    const shown = section.items.length + (results?.top.filter((item) => itemSection(item) === id).length ?? 0)
    const more = !scope && (section.total > shown || section.more)
    // a count only says something when the section holds more than it shows
    const heading = `${SECTION_HEADING[id]}${more ? ` · ${section.more ? `${section.total}+` : section.total}` : ''}`
    return (
      <CommandGroup key={id} heading={scope ? undefined : heading} className={GROUP} data-section={id}>
        {section.items.map(resultItem)}
        {more ? (
          <CommandItem value={`more:${id}`} className="h-8 gap-2.5 px-2.5 text-xs text-muted-foreground" onSelect={() => takeChip(id as SearchScope, '', query)}>
            <span className="size-4 shrink-0" />
            Show all {SECTION_HEADING[id].toLowerCase()}
            <Kbd className="ml-auto px-1.5 text-[0.6875rem]">⇥</Kbd>
          </CommandItem>
        ) : null}
      </CommandGroup>
    )
  }

  const recentGroup = !searching && recent.length > 0 ? (
    <CommandGroup heading="Recent" className={GROUP} data-section="recent">
      {recent.map(resultItem)}
    </CommandGroup>
  ) : null
  const describe = guest ? 'chats' : [available.includes('tasks') && 'tasks', available.includes('docs') && 'docs', available.includes('chat') && 'chats', available.includes('mail') && 'mail'].filter(Boolean).join(', ')
  // When the entries change (a key typed, results in, another tab), the first one is selected again, so ↵ opens what
  // leads the list. cmdk keeps a selection while its item exists, which left ↵ on the entry that led the list before.
  useLayoutEffect(() => {
    const first = listRef.current?.querySelector('[cmdk-item]')?.getAttribute('data-value')
    if (first) setSelected(first)
  }, [results, query, scope, target, recentItems.data])
  const selectedItem = itemsByKey.get(selected) ?? null
  // The preview choice alone sets the width: a palette that widened when the first results came in jumped under the
  // pointer while typing.
  const showPreview = previewOpen
  const loading = searching && search.isFetching && !results

  return (
    <CommandDialog
      open
      onOpenChange={(next) => { if (!next) onClose() }}
      title="Command palette"
      description={`Search ${describe}, or jump to a task by its ID. Type a tab name and press Tab to search only there.`}
      // the pink tint of the dark shell, like the sidebar menus, with the custom theme (`theme` is empty without one)
      // no entrance or exit animation: the palette opens many times a day, and keys typed at once must land
      className={cn('top-[12vh] h-[min(70vh,34rem)] bg-sidebar-popover data-open:animate-none! data-closed:animate-none! dark:ring-sidebar-tint/22', showPreview ? 'sm:max-w-[576px] md:max-w-[880px]' : 'sm:max-w-[576px]')}
      style={theme.style}
    >
      {/* `shouldFilter={false}`: the entry list is already filtered here (results come filtered from the server), so
          cmdk only owns the selection and keyboard navigation. */}
      {/* the scheme class sets the default tokens again, so the theme's go on the same element */}
      <Command
        shouldFilter={false}
        value={selected}
        onValueChange={setSelected}
        onKeyDown={keyDown}
        // the search field sits on the dialog itself, without a box of its own: the results card below is the only box
        className={cn('min-h-0 bg-transparent p-0 [&_[data-slot=input-group]]:h-11! [&_[data-slot=input-group]]:border-transparent! [&_[data-slot=input-group]]:bg-transparent! [&_[data-slot=command-input]]:text-[0.9375rem] [&_[data-slot=input-group-addon]]:hidden [&_[data-slot=input-group]]:pl-1', theme.scheme)}
        style={theme.style}
      >
        {/* The field reads left to right: the search icon, the channel or project a search is narrowed to, the words.
            A tab alone needs no chip: the selected tab below already says where the search looks. */}
        <div className="relative flex shrink-0 items-center" data-scope={scope ?? undefined}>
          <SearchIcon aria-hidden className="ml-3.5 size-4 shrink-0 text-muted-foreground/60" />
          {scope && target ? (
            <button
              type="button"
              className="ml-2 flex h-6 shrink-0 items-center gap-1 rounded-md bg-sidebar-tint/15 pr-1.5 pl-2 text-xs font-medium text-foreground"
              aria-label={`Searching ${target.label} only. Remove`}
              onClick={() => { setTarget(null); setScopeText(''); inputRef.current?.focus() }}
              data-scope-chip={scope}
            >
              {target.label}
              <CloseCircle className="size-3 text-muted-foreground" />
            </button>
          ) : null}
          <div className="min-w-0 flex-1">
            <CommandInput
              ref={inputRef}
              autoFocus
              className="pr-36"
              placeholder={target ? `Search ${target.label}…` : scope ? `Search ${SCOPE_LABEL[scope].toLowerCase()}…` : `Search ${describe}, or type a task ID…`}
              value={query}
              onValueChange={change}
            />
          </div>
          <span className="pointer-events-none absolute top-1/2 right-3 flex -translate-y-1/2 items-center gap-1.5 text-[0.6875rem] text-muted-foreground/80">
            {hint ? <span data-scope-hint={hint}>Search {SCOPE_LABEL[hint]} <Kbd className="px-1.5 text-[0.6875rem]">⇥ Tab</Kbd></span> : targetHinted ? <span data-scope-hint={targetHinted.token}>Search {targetHinted.label} <Kbd className="px-1.5 text-[0.6875rem]">⇥ Tab</Kbd></span> : <Kbd className="px-1.5 text-[0.6875rem] text-muted-foreground/70">esc</Kbd>}
          </span>
        </div>
        {available.length > 1 ? (
          <div role="tablist" aria-label="Search in" className="flex shrink-0 gap-1 px-3 pb-1">
            {[null, ...available].map((tab) => (
              <button
                key={tab ?? 'all'}
                type="button"
                role="tab"
                aria-selected={scope === tab}
                className={cn('h-6 rounded-md px-2 text-xs text-muted-foreground hover:text-foreground', scope === tab && 'bg-sidebar-tint/12 text-foreground')}
                onClick={() => { chooseScope(tab); inputRef.current?.focus() }}
              >
                {tab ? SCOPE_LABEL[tab] : 'All'}
              </button>
            ))}
          </div>
        ) : null}
        <div ref={listRef} className="mx-1.5 mt-1 mb-1.5 flex min-h-0 flex-1 overflow-hidden rounded-lg bg-background ring-1 ring-border dark:bg-[color-mix(in_oklab,var(--sidebar-popover),white_3%)] dark:ring-sidebar-tint/12">
          <CommandList className="max-h-none min-h-0 flex-1 p-1 dark:**:data-[slot=command-item]:data-selected:bg-sidebar-tint/10">
            <CommandEmpty className="p-6 text-[0.8125rem] text-muted-foreground">
              {loading ? 'Searching…' : scope && !searching ? `Type to search ${SCOPE_LABEL[scope].toLowerCase()}.` : `No results for “${query}”`}
            </CommandEmpty>
            {suggestions.length > 0 ? (
              <CommandGroup heading="Filters" className={GROUP} data-section="suggestions">
                {suggestions.map((suggestion) => (
                  <CommandItem
                    key={`${suggestion.token}:${suggestion.replace.start}`}
                    value={`suggest:${suggestion.token}:${suggestion.replace.start}`}
                    data-kind="suggestion"
                    className="h-8 gap-2.5 px-2.5 text-[0.8125rem]"
                    onSelect={() => takeSuggestion(suggestion)}
                  >
                    <Filter className="size-4 shrink-0 text-muted-foreground/70" />
                    <span className="min-w-0 flex-1 truncate">{suggestion.label}</span>
                    <CommandShortcut className="max-w-[45%] truncate font-mono text-[0.6875rem] tracking-normal text-muted-foreground/70">{suggestion.token}</CommandShortcut>
                  </CommandItem>
                ))}
              </CommandGroup>
            ) : null}
            {entryGroup('Commands', contextual)}
            {results?.corrected ? (
              <p className="px-2.5 pt-1.5 pb-1 text-xs text-muted-foreground" data-corrected>
                Showing results for <strong className="font-semibold text-foreground">{results.corrected}</strong>
              </p>
            ) : null}
            {/* a query that names a destination ("set" → Settings) puts navigation before everything found */}
            {searching && navigationNamed ? sectionGroup('navigation') : null}
            {results && results.top.length > 0 ? (
              <CommandGroup heading="Top results" className={GROUP} data-section="top">
                {results.top.map(resultItem)}
              </CommandGroup>
            ) : null}
            {/* in Docs, the items opened last come before navigation */}
            {here === 'docs' ? recentGroup : null}
            {searching
              ? order.filter((id) => !(navigationNamed && id === 'navigation')).map(sectionGroup)
              : scope ? null : entryGroup('Navigation', navigation.slice(0, recentCount > 0 ? 5 : 9), { 'data-section': 'navigation' })}
            {here === 'docs' ? null : recentGroup}
            {entryGroup('General', general)}
            {results?.partial ? <p className="px-2.5 py-1.5 text-xs text-muted-foreground">Some results took too long and are left out.</p> : null}
          </CommandList>
          {showPreview ? <SearchPreview item={selectedItem} workspaceId={workspace.id} context={context} /> : null}
        </div>
        <div className="flex shrink-0 items-center gap-3 px-3 pb-2 text-[0.6875rem] text-muted-foreground/80">
          <span aria-hidden><Kbd className="px-1 text-[0.6875rem]">↑↓</Kbd> move</span>
          <span aria-hidden><Kbd className="px-1 text-[0.6875rem]">↵</Kbd> open</span>
          <span aria-hidden><Kbd className="px-1 text-[0.6875rem]">⌘↵</Kbd> new tab</span>
          <span aria-hidden><Kbd className="px-1 text-[0.6875rem]">⇥</Kbd> {scope ? 'next tab' : 'tabs'}</span>
          {scope === 'mail' ? <span aria-hidden><Kbd className="px-1 text-[0.6875rem]">⌘⇧↵</Kbd> open in Mail</span> : null}
          <button
            type="button"
            className="ml-auto hidden hover:text-foreground md:inline"
            onClick={() => setPreviewOpen((open) => { savePreviewChoice(!open); return !open })}
          >
            <Kbd className="px-1 text-[0.6875rem]">⌘⇧P</Kbd> {previewOpen ? 'hide preview' : 'preview'}
          </button>
        </div>
      </Command>
    </CommandDialog>
  )
}

const NO_CONVERSATIONS: Conversation[] = []

