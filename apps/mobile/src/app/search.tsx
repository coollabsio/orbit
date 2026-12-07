import type { SearchItem, SearchResults, Suggestion, TextRange } from '@orbit/api/generated/types.gen'
import { SCOPES, SCOPE_LABEL, type ScopeTarget, scopeHint, takeScope, targetHint, targetQuery, type SearchScope } from '@orbit/api/searchScopes'
import { type Href, router } from 'expo-router'
import { useMemo, useState } from 'react'
import { Pressable, ScrollView, SectionList, View } from 'react-native'

import { PersonSheet } from '../components/chat/Safety'
import { decodeMentions, leadToFirstMatch, splitByRanges } from '../data/chat'
import { useMailEnabled } from '../hooks/mail'
import { useRecentItems, useSearchEverything } from '../hooks/search'
import { useIsGuest } from '../orbit-context'
import { useConversations, usePeople, useProjects } from '../queries'
import { alpha, useTheme } from '../theme'
import { EmptyState, ErrorView, Icon, IconButton, type IconName, LoadingView, PaneHeader, SafeAreaView, Text } from '../ui'
import { TextInput } from '../ui/scaled'

const SECTION_TITLE: Record<SearchScope, string> = SCOPE_LABEL

/** Where a result opens in the app; `null` for a person (a sheet offers to message them). */
function itemHref(item: SearchItem): Href | null {
  switch (item.kind) {
    case 'task': return `/tasks/${item.id}`
    case 'task_comment': return `/tasks/${item.task_id}`
    case 'project': return `/tasks?project=${encodeURIComponent(item.id)}`
    case 'pull': {
      const [owner, repo] = item.repository.split('/')
      return owner && repo ? `/pulls/${owner}/${repo}/${item.number}` : null
    }
    case 'page': return `/docs/${item.id}`
    case 'page_comment': return `/docs/${item.page_id}`
    case 'conversation': return `/chat/${item.id}`
    case 'message':
      return item.message.thread_root_id ? `/chat/thread/${item.message.thread_root_id}` : `/chat/${item.conversation_id}?message=${encodeURIComponent(item.message.id)}`
    case 'mail': return `/mail/${item.id}`
    case 'person': return null
  }
}

/** The tab a result belongs to. */
function itemScope(item: SearchItem): SearchScope {
  switch (item.kind) {
    case 'task': case 'task_comment': case 'project': case 'pull': return 'tasks'
    case 'page': case 'page_comment': return 'docs'
    case 'conversation': case 'message': return 'chat'
    case 'mail': return 'mail'
    case 'person': return 'people'
  }
}

function itemKey(item: SearchItem): string {
  switch (item.kind) {
    case 'message': return `message:${item.message.id}`
    case 'task_comment': case 'page_comment': return `${item.kind}:${item.comment_id}`
    case 'pull': return `pull:${item.repository}#${item.number}`
    default: return `${item.kind}:${item.id}`
  }
}

/** One row: the same columns for every kind (icon, title over an optional detail, meta at the right edge). */
interface Row {
  icon: IconName
  title: string
  titleRanges?: readonly (readonly [number, number])[]
  detail?: string
  detailRanges?: readonly (readonly [number, number])[]
  meta: string
}

/** A mail passage without the message it replies to (from "On <date>, <name> wrote:" on), as on the web. */
function withoutQuotedReply(text: string): string {
  const cut = text.search(/\s(?:On\s.{4,160}?\swrote:|-{3,}\s*Original Message)/)
  return (cut > 0 ? text.slice(0, cut) : text).trim()
}

const ranges = (list: readonly TextRange[] | undefined) => (list ?? []).map((range) => [range.start, range.end] as const)

function rowOf(item: SearchItem, names: { person: (id: string | null | undefined) => string; channel: (id: string) => string; decode: (body: string) => string }): Row {
  switch (item.kind) {
    case 'task':
      // the ID names the project too
      return { icon: 'tasks', title: item.title, titleRanges: ranges(item.title_highlights), detail: item.snippet || undefined, detailRanges: ranges(item.snippet_highlights), meta: item.number ? `${item.project_key}-${item.number}` : item.project_name }
    case 'task_comment':
      return { icon: 'comment', title: item.task_title, detail: `${names.person(item.author_id)}: ${item.snippet}`, meta: item.number ? `${item.project_key}-${item.number}` : 'Comment' }
    case 'project':
      return { icon: 'kanban', title: item.name, titleRanges: ranges(item.title_highlights), meta: `Project ${item.project_key}` }
    case 'pull':
      return { icon: 'code', title: item.title, titleRanges: ranges(item.title_highlights), meta: `${item.repository} #${item.number}` }
    case 'page':
      return { icon: 'docs', title: item.title || 'Untitled', titleRanges: item.title ? ranges(item.title_highlights) : [], detail: item.snippet || undefined, detailRanges: ranges(item.snippet_highlights), meta: item.database_title !== null ? `Row · ${item.database_title || 'Untitled'}` : item.private ? 'Private' : '' }
    case 'page_comment':
      return { icon: 'comment', title: item.page_title || 'Untitled', detail: `${names.person(item.author_id)}: ${item.snippet}`, meta: 'Comment' }
    case 'conversation':
      return { icon: item.name ? 'hashtag' : 'user', title: item.name || item.member_names.join(', '), detail: item.topic || undefined, meta: item.name ? 'Channel' : 'Direct message' }
    case 'message': {
      const body = names.decode(item.message.body)
      return { icon: 'chat', title: body, titleRanges: body === item.message.body ? item.ranges.map(([start = 0, end = 0]) => [start, end] as const) : [], meta: [names.channel(item.conversation_id), names.person(item.message.author_id)].filter(Boolean).join(' · ') }
    }
    case 'mail': {
      // the sender leads the passage, as a comment's author does
      const sender = item.from[0]?.name || item.from[0]?.address || 'Unknown sender'
      const passage = withoutQuotedReply(item.snippet)
      return { icon: 'mail', title: item.subject || '(no subject)', detail: passage ? `${sender}: ${passage}` : sender, meta: new Date(item.last_message_at).toLocaleDateString(undefined, { month: 'short', day: 'numeric' }) }
    }
    case 'person':
      return { icon: 'user', title: item.display_name, titleRanges: ranges(item.title_highlights), detail: item.title ?? undefined, meta: item.email }
  }
}

/** One line with the matched words in semibold (Uniwind does not merge classes: a match gets its own set). */
function Highlighted({ text, marks, className, matchClassName }: { text: string; marks: readonly (readonly [number, number])[] | undefined; className: string; matchClassName: string }) {
  return (
    <Text numberOfLines={1} className={className}>
      {leadToFirstMatch(splitByRanges(text, (marks ?? []).map(([start, end]) => [start, end])), 40).map((segment, index) =>
        segment.match ? <Text key={index} className={matchClassName}>{segment.text}</Text> : segment.text,
      )}
    </Text>
  )
}

/**
 * The web's ⌘K at phone size: one search over tasks, docs, chat, mail and people, with the same tabs. A tab word with
 * a colon (`mail:`) or a tap on the offered tab searches that tab only; `#general` or a project's name offers that
 * channel or project. Filters the words may mean ("from sam", "last week") are offered as chips, applied when tapped.
 * A result opens where it lives.
 */
export default function SearchScreen() {
  const { colors, scheme } = useTheme()
  const guest = useIsGuest()
  const mailEnabled = useMailEnabled()
  const people = usePeople()
  const conversations = useConversations().data ?? []
  const available = useMemo(() => SCOPES.filter((scope) => (guest ? scope === 'chat' : scope !== 'mail' || mailEnabled)), [guest, mailEnabled])
  const [query, setQuery] = useState('')
  const [scope, setScope] = useState<SearchScope | null>(null)
  // a tab narrowed to one channel or project: its filter goes with the query
  const [target, setTarget] = useState<ScopeTarget | null>(null)
  const [person, setPerson] = useState<{ id: string; name: string } | null>(null)
  const projects = useProjects(!guest).data
  const { search, sent } = useSearchEverything(targetQuery(target, query), scope)
  const recentItems = useRecentItems()
  const searching = query.trim() !== '' || target !== null
  // before typing: what was opened last (in a tab, of that kind)
  const recent = searching ? [] : (recentItems.data ?? []).filter((item) => !scope || itemScope(item) === scope)
  const results: SearchResults | undefined = searching ? search.data : undefined
  const hint = scope ? null : scopeHint(query, available)
  const targetHinted = scope || hint ? null : targetHint(query, available, conversations.filter((conversation) => conversation.kind !== 'dm'), projects ?? [])
  // only while the results answer what is typed: their ranges point into it
  const suggestions = results && !search.isPlaceholderData && sent === targetQuery(target, query).slice(0, 200) ? results.suggestions : []
  const chooseScope = (next: SearchScope | null) => {
    setScope(next)
    setTarget(null)
  }
  const narrow = (next: ScopeTarget) => {
    setScope(next.scope)
    setTarget(next)
    setQuery('')
  }
  /** Puts the filter word in place of the phrase it was offered for; the search then applies it. */
  const takeSuggestion = (suggestion: Suggestion) => {
    const offset = query.length - query.trimStart().length - (target ? target.token.length + 1 : 0)
    const start = suggestion.replace.start + offset
    const end = suggestion.replace.end + offset
    if (start < 0 || end > query.length) return
    const after = query.slice(end)
    setQuery(`${query.slice(0, start)}${suggestion.token}${after.startsWith(' ') ? '' : ' '}${after}`)
  }
  const muted = alpha(colors.mutedForeground, 0.7)

  const change = (value: string) => {
    const taken = scope ? null : takeScope(value, available)
    if (taken) {
      setScope(taken.scope)
      setQuery(taken.rest)
    } else setQuery(value)
  }

  const names = {
    person: (id: string | null | undefined) => people.find((candidate) => candidate.id === id)?.name ?? 'Someone',
    channel: (id: string) => {
      const conversation = conversations.find((candidate) => candidate.id === id)
      return conversation ? (conversation.kind === 'dm' ? 'Direct message' : `#${conversation.name}`) : ''
    },
    decode: (body: string) => decodeMentions(body, people, conversations.map((conversation) => ({ id: conversation.id, name: conversation.name }))),
  }

  const sections = [
    ...(recent.length ? [{ key: 'recent', title: 'Recent', more: null as SearchScope | null, data: recent }] : []),
    ...(results?.top.length ? [{ key: 'top', title: 'Top results', more: null as SearchScope | null, data: results.top }] : []),
    ...(results?.sections ?? []).map((section) => ({
      key: section.kind,
      // a count only says something when the section holds more than it shows
      title: `${SECTION_TITLE[section.kind]}${!scope && (section.total > section.items.length || section.more) ? ` · ${section.more ? `${section.total}+` : section.total}` : ''}`,
      more: !scope && (section.total > section.items.length || section.more) ? section.kind : null,
      data: section.items,
    })),
  ]

  const open = (item: SearchItem) => {
    if (item.kind === 'person') {
      setPerson({ id: item.id, name: item.display_name })
      return
    }
    const href = itemHref(item)
    if (href) router.push(href)
  }

  return (
    <SafeAreaView edges={['top', 'left', 'right']} className="flex-1 bg-background">
      <PaneHeader className="min-h-12 px-3">
        <IconButton icon="back" label="Back" color={muted} onPress={() => (router.canGoBack() ? router.back() : router.navigate('/'))} />
        <View className="flex-1 h-9 flex-row items-center gap-2 px-2.5 rounded-lg bg-secondary/60">
          <Icon name="search" size={16} color={colors.mutedForeground} />
          {/* a tab alone needs no chip (the selected tab says it); a channel or project the search is narrowed to does */}
          {scope && target ? (
            <Pressable accessibilityRole="button" accessibilityLabel={`Searching ${target.label} only. Remove`} onPress={() => setTarget(null)} className="h-6 max-w-[40%] flex-row items-center gap-1 rounded-md bg-primary/14 px-2 active:opacity-80">
              <Text numberOfLines={1} className="shrink font-noto-medium text-[12px]">{target.label}</Text>
              <Icon name="close" size={12} color={colors.mutedForeground} />
            </Pressable>
          ) : null}
          <TextInput
            autoFocus
            value={query}
            onChangeText={change}
            returnKeyType="search"
            placeholder={target ? `Search ${target.label}` : scope ? `Search ${SCOPE_LABEL[scope].toLowerCase()}` : 'Search everything'}
            accessibilityLabel="Search"
            placeholderTextColor={colors.mutedForeground}
            selectionColor={colors.primary}
            keyboardAppearance={scheme}
            autoCapitalize="none"
            autoCorrect={false}
            onKeyPress={(event) => {
              // Backspace on an empty field removes the tab
              if (event.nativeEvent.key === 'Backspace' && query === '' && scope) chooseScope(null)
            }}
            className="font-noto text-[16px] leading-[1.45] flex-1 py-0 text-foreground"
          />
          {hint ? (
            <Pressable accessibilityRole="button" accessibilityLabel={`Search ${SCOPE_LABEL[hint]} only`} onPress={() => { setScope(hint); setQuery('') }} className="h-6 justify-center rounded-md border border-border px-2 active:bg-muted">
              <Text className="text-[12px] text-muted-foreground">Search {SCOPE_LABEL[hint]}</Text>
            </Pressable>
          ) : targetHinted ? (
            <Pressable accessibilityRole="button" accessibilityLabel={`Search ${targetHinted.label} only`} onPress={() => narrow(targetHinted)} className="h-6 max-w-[45%] justify-center rounded-md border border-border px-2 active:bg-muted">
              <Text numberOfLines={1} className="text-[12px] text-muted-foreground">Search {targetHinted.label}</Text>
            </Pressable>
          ) : null}
        </View>
      </PaneHeader>
      {available.length > 1 ? (
        <ScrollView horizontal showsHorizontalScrollIndicator={false} keyboardShouldPersistTaps="handled" contentContainerClassName="gap-1 px-3 py-1.5" className="grow-0">
          {[null, ...available].map((tab) => (
            <Pressable
              key={tab ?? 'all'}
              accessibilityRole="tab"
              accessibilityState={{ selected: scope === tab }}
              onPress={() => chooseScope(tab)}
              className={`h-7 justify-center rounded-md px-2.5 ${scope === tab ? 'bg-muted' : 'active:bg-muted'}`}
            >
              <Text className={`text-[13px] ${scope === tab ? 'font-noto-medium text-foreground' : 'text-muted-foreground'}`}>{tab ? SCOPE_LABEL[tab] : 'All'}</Text>
            </Pressable>
          ))}
        </ScrollView>
      ) : null}
      {suggestions.length > 0 ? (
        <ScrollView horizontal showsHorizontalScrollIndicator={false} keyboardShouldPersistTaps="handled" contentContainerClassName="gap-1.5 px-3 pb-1.5" className="grow-0">
          {suggestions.map((suggestion) => (
            <Pressable
              key={`${suggestion.token}:${suggestion.replace.start}`}
              accessibilityRole="button"
              accessibilityLabel={`Filter: ${suggestion.label}`}
              accessibilityHint={`Replaces the words with ${suggestion.token}`}
              onPress={() => takeSuggestion(suggestion)}
              className="h-7 flex-row items-center gap-1.5 rounded-full border border-border px-2.5 active:bg-muted"
            >
              <Icon name="filter" size={12} color={muted} />
              <Text className="text-[12px] text-foreground">{suggestion.label}</Text>
            </Pressable>
          ))}
        </ScrollView>
      ) : null}
      {searching && search.isPending ? (
        <LoadingView />
      ) : searching && search.isError && !results ? (
        <ErrorView error={search.error} onRetry={() => void search.refetch()} />
      ) : !searching && recent.length === 0 ? (
        <EmptyState icon="search" title={scope ? `Search ${SCOPE_LABEL[scope].toLowerCase()}` : 'Search everything'} description="Tasks, docs, chats, mail and people. Type a tab name with a colon, such as mail:, to search one tab." />
      ) : sections.length === 0 ? (
        <EmptyState icon="search" title={query.trim() ? `No results for "${query.trim()}"` : `Nothing in ${target?.label ?? 'this tab'} yet`} description="Try other words or another tab." />
      ) : (
        <SectionList
          sections={sections}
          keyExtractor={(item) => itemKey(item)}
          keyboardShouldPersistTaps="handled"
          stickySectionHeadersEnabled={false}
          contentContainerClassName="p-2 pb-8"
          ListHeaderComponent={
            results?.corrected ? (
              <Text className="px-2 pb-1 text-[12px] text-muted-foreground">
                Showing results for <Text className="font-noto-semibold text-[12px] text-foreground">{results.corrected}</Text>
              </Text>
            ) : undefined
          }
          // in a tab, its one section's heading would only repeat the tab
          renderSectionHeader={({ section }) => (scope && section.key !== 'recent' ? null : <Text className="px-2 pt-3 pb-1 font-noto-medium text-[12px] text-muted-foreground">{section.title}</Text>)}
          renderSectionFooter={({ section }) =>
            section.more ? (
              <Pressable accessibilityRole="button" onPress={() => chooseScope(section.more)} className="px-2.5 py-2 rounded-md active:bg-muted">
                <Text className="text-[12px] text-muted-foreground">Show all {SCOPE_LABEL[section.more].toLowerCase()}</Text>
              </Pressable>
            ) : null
          }
          renderItem={({ item }) => {
            const row = rowOf(item, names)
            return (
              <Pressable accessibilityRole="link" accessibilityLabel={row.title} onPress={() => open(item)} className="flex-row items-center gap-2.5 px-2.5 py-2 rounded-md active:bg-muted">
                <Icon name={row.icon} size={16} color={muted} />
                <View className="flex-1 min-w-0">
                  <Highlighted text={row.title} marks={row.titleRanges} className="font-noto-medium text-[14px] leading-[19px]" matchClassName="font-noto-semibold text-[14px] leading-[19px]" />
                  {row.detail ? <Highlighted text={row.detail} marks={row.detailRanges} className="text-[12px] leading-[16px] text-muted-foreground" matchClassName="font-noto-semibold text-[12px] leading-[16px] text-foreground" /> : null}
                </View>
                {row.meta ? <Text numberOfLines={1} className="max-w-[35%] text-[11px] text-muted-foreground/70">{row.meta}</Text> : null}
              </Pressable>
            )
          }}
        />
      )}
      <PersonSheet person={person} onClose={() => setPerson(null)} />
    </SafeAreaView>
  )
}
