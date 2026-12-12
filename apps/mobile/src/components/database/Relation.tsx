/** Relation and rollup values at phone size (spec P3 11.8): related pages as pills that open the row, a read-only rollup, and the search sheet that links pages. */
import { hiddenLinks, MAX_RELATION_LINKS, relatedTitle, rollupHidesPages, type RelationProperty, type RollupProperty } from '@orbit/database/relations'
import type { CellValue, DatabaseRelatedPage, Property, Row, ViewContext } from '@orbit/database/types'
import { cellOf, displayText } from '@orbit/database/values'
import { router } from 'expo-router'
import { useState } from 'react'
import { Pressable, View } from 'react-native'

import { titleSearchRequest } from '../../data/database-rows'
import { useDatabase, useRememberRelatedPages, useRowPages } from '../../hooks/database'
import { useDebounced } from '../../hooks/debounced'
import { Text } from '../../ui'
import { SheetList, SheetNote, SheetRow, SheetSearch } from '../tasks/Sheet'
import { Pill } from './cells'

/** Rows the sheet lists under the linked ones at once; typing narrows them. */
const PICKER_ROWS = 50
/** The search waits for typing to pause before it queries (spec 4.4). */
const SEARCH_DELAY_MS = 250
const NO_PROPERTIES: Property[] = []

/** A relation value: a pill per related page (a tap opens it), then "+N without access". */
export function RelationValue({ property, row, ctx }: { property: RelationProperty; row: Row; ctx: ViewContext }) {
  const value = cellOf(row, property)
  const ids = value?.kind === 'pages' ? value.ids : []
  const hidden = hiddenLinks(row, property.id)
  if (ids.length === 0 && hidden === 0) return null
  return (
    <View className="flex-row flex-wrap items-center gap-1 min-w-0">
      {ids.map((id) => {
        const title = relatedTitle(ctx, id) ?? 'Untitled'
        const icon = ctx.relatedPages?.[id]?.icon
        return (
          <Pressable key={id} accessibilityRole="link" accessibilityLabel={`Open ${title}`} hitSlop={4} onPress={() => router.push(`/docs/${id}`)} className="max-w-full active:opacity-60">
            <Pill color="default" label={icon ? `${icon} ${title}` : title} />
          </Pressable>
        )
      })}
      {hidden > 0 ? <Text className="text-[12px] text-muted-foreground">+{hidden} without access</Text> : null}
    </View>
  )
}

/** A rollup value, read-only: a list as pills, a number or a date as text; a note when pages the viewer cannot read are left out. */
export function RollupValue({ property, row, ctx, chip }: { property: RollupProperty; row: Row; ctx: ViewContext; chip: boolean }) {
  const value = cellOf(row, property)
  const hiddenNote = !chip && rollupHidesPages(row, property) ? <Text className="text-[12px] text-muted-foreground">Some pages are hidden</Text> : null
  if (!value) return hiddenNote
  const content =
    value.kind === 'list' ? (
      <View className="flex-row flex-wrap gap-1 min-w-0">
        {value.items.map((item, index) => (
          <Pill key={index} color="default" label={item} />
        ))}
      </View>
    ) : chip ? (
      <View className="h-5 max-w-full justify-center px-1.5 rounded-[4px] border border-border">
        <Text numberOfLines={1} className="text-[12px] leading-4 text-muted-foreground">
          {displayText(property, value, ctx)}
        </Text>
      </View>
    ) : (
      <Text className="text-[14px] text-muted-foreground">{displayText(property, value, ctx)}</Text>
    )
  return hiddenNote ? (
    <View className="gap-0.5">
      {content}
      {hiddenNote}
    </View>
  ) : (
    content
  )
}

/**
 * The relation sheet: the linked pages, then the first 50 rows of the target database whose title matches the search
 * (the server searches). Each tap saves; a one-page relation replaces its page and closes. `relatedPages` names the
 * pages the row links to already.
 */
export function RelationEditor({ property, row, relatedPages, onCommit, onDone }: {
  property: RelationProperty
  row: Row
  relatedPages?: Readonly<Record<string, DatabaseRelatedPage>>
  onCommit: (value: CellValue | null) => void
  onDone: () => void
}) {
  const targetId = property.config.database_id
  const target = useDatabase(targetId)
  const remember = useRememberRelatedPages()
  const value = cellOf(row, property)
  const [ids, setIds] = useState(value?.kind === 'pages' ? value.ids : [])
  const [query, setQuery] = useState('')
  const term = useDebounced(query, SEARCH_DELAY_MS)
  const [timeZone] = useState(() => Intl.DateTimeFormat().resolvedOptions().timeZone)
  const properties = target.data?.properties ?? NO_PROPERTIES
  const found = useRowPages(targetId, target.data ? titleSearchRequest(properties, term, timeZone, PICKER_ROWS) : null, properties)
  /** The pages linked in this sheet, as the list showed them: a later search no longer lists them. */
  const [picked, setPicked] = useState<Readonly<Record<string, DatabaseRelatedPage>>>({})
  const [notice, setNotice] = useState<string | null>(null)
  const one = property.config.limit === 'one'
  const rows = found.rows
  const pageOf = (id: string): DatabaseRelatedPage | undefined => {
    const loaded = rows.find((candidate) => candidate.id === id)
    return loaded ? { title: loaded.title, icon: loaded.icon, database_id: targetId } : (picked[id] ?? relatedPages?.[id])
  }
  const titleOf = (id: string) => pageOf(id)?.title || 'Untitled'
  const needle = query.trim().toLowerCase()
  const linked = ids.filter((id) => needle === '' || titleOf(id).toLowerCase().includes(needle))
  const candidates = rows.filter((candidate) => !ids.includes(candidate.id))
  const hidden = hiddenLinks(row, property.id)
  const failed = target.isError || found.query.isError
  const loading = !failed && (target.isPending || found.query.isPending)

  const commit = (next: string[]) => {
    const pages: Record<string, DatabaseRelatedPage> = {}
    for (const id of next) {
      const page = pageOf(id)
      if (page) pages[id] = page
    }
    remember(row.id, pages)
    setPicked((current) => ({ ...current, ...pages }))
    setIds(next)
    onCommit(next.length > 0 ? { kind: 'pages', ids: next } : null)
  }
  const toggle = (id: string) => {
    setNotice(null)
    if (one) {
      commit(ids[0] === id ? [] : [id])
      onDone()
    } else if (ids.includes(id)) commit(ids.filter((other) => other !== id))
    else if (ids.length >= MAX_RELATION_LINKS) setNotice(`A relation links at most ${MAX_RELATION_LINKS} pages.`)
    else commit([...ids, id])
  }
  const rowLabel = (icon: string | null | undefined, title: string) => (icon ? `${icon} ${title}` : title)

  return (
    <>
      <SheetSearch value={query} onChange={setQuery} placeholder={`Search ${target.data?.database.title || 'pages'}…`} />
      <SheetList>
        {linked.map((id) => (
          <SheetRow key={id} label={rowLabel(pageOf(id)?.icon, titleOf(id))} checked onPress={() => toggle(id)} />
        ))}
        {candidates.map((candidate) => (
          <SheetRow key={candidate.id} label={rowLabel(candidate.icon, candidate.title || 'Untitled')} onPress={() => toggle(candidate.id)} />
        ))}
        {failed ? <SheetNote tone="destructive">You cannot open the related database.</SheetNote> : null}
        {loading ? <SheetNote>Loading…</SheetNote> : null}
        {found.data && linked.length === 0 && candidates.length === 0 ? <SheetNote>No pages</SheetNote> : null}
        {notice ? <SheetNote tone="destructive">{notice}</SheetNote> : null}
        {hidden > 0 ? <SheetNote>{hidden === 1 ? '1 linked page you cannot open stays linked.' : `${hidden} linked pages you cannot open stay linked.`}</SheetNote> : null}
      </SheetList>
    </>
  )
}
