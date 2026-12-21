/**
 * A database page at phone size (spec 8): the page header, the view picker, search, Filter and Sort, then the rows of
 * a table view as a list (title and the first 3 visible properties), a list view (all its visible properties), a
 * calendar view as a month grid with a day list, a gallery as a grid of cards, a timeline as a list by month, or the columns of a board view, one screen wide
 * each (with sub-groups, a lane picker shows one lane at a time). View changes save for everyone after 500 ms, or stay on this device for viewers who cannot change views (D1).
 * Each view loads its rows a page at a time from `POST …/query` (spec 4.4); rows added here stay pinned where they were added until the view changes.
 */
import { groupIdsOf, groupName, groupRows, groupValues, laneRows, moveValues, type BoardGroup } from '@orbit/database/board'
import { EMPTY_FILTER, filterRules } from '@orbit/database/filter'
import { ruleSummary, simpleRules } from '@orbit/database/meta'
import { newRowValues } from '@orbit/database/newRow'
import { PAGE_ROWS, rowWindow, windowRows, type Pin, type RowsRequest } from '@orbit/database/pages'
import { defaultTemplate, templateFill, templatesOf } from '@orbit/database/templates'
import type { Database, DatabaseView as View_, GroupProperty, LaneProperty, Property, Row, ViewConfig, ViewContext } from '@orbit/database/types'
import { filledProperties, options, parseRow } from '@orbit/database/values'
import { groupable, laneable, repairConfig, withGroupBy } from '@orbit/database/view'
import { withRelatedPages } from '@orbit/database/relations'
import { useQueryClient } from '@tanstack/react-query'
import { router } from 'expo-router'
import { type ReactElement, useEffect, useState } from 'react'
import { FlatList, Pressable, ScrollView, useWindowDimensions, View } from 'react-native'

import { advancedFilterLabel, listProperties, moveTargets, pickView, PROPERTY_ICONS, sortedViews, summaryLines, VIEW_ICONS, viewStorageKey } from '../../data/database'
import { fetchAllRows, viewRequest, withPageRelations, type ViewRequest } from '../../data/database-rows'
import { keys } from '../../data/keys'
import {
  loadNext,
  type Notify,
  useCreatedRows,
  useCreateRow,
  useDatabase,
  useFirstPage,
  useHostLocked,
  useRowPages,
  useUpdateValues,
  useViewContext,
  useViewDrafts,
  useViewProblem,
  useWorkspaceReadOnly,
} from '../../hooks/database'
import { useDebounced } from '../../hooks/debounced'
import { useOrbit } from '../../orbit-context'
import { storage } from '../../storage'
import { alpha, useTheme } from '../../theme'
import { Avatar, Button, ErrorView, Icon, IconButton, LoadingView, PullRefresh, Text } from '../../ui'
import { TextInput } from '../../ui/scaled'
import { Sheet, SheetList, SheetNote, SheetRow, useSheet } from '../tasks/Sheet'
import { ButtonPressContext } from './ButtonCell'
import { Calendar } from './Calendar'
import { Gallery } from './Gallery'
import { TimelineList } from './TimelineList'
import { FormFill, FormViewPicker } from './FormFill'
import { CellValue, ChoiceRow, OptionPill, PageLoader, RowTitle } from './cells'
import { shareViewCsv } from './csvShare'
import { FilterContent, SortContent } from './ViewSheets'

/** Cards each board column loads before "Show more", as on the web. */
const PAGE = 50
/** The search waits for typing to pause before it queries (spec 4.4). */
const SEARCH_DELAY_MS = 250
const NO_PROPERTIES: Property[] = []
/** A board column's share of the screen width: the next column peeks in. */
const COLUMN_SHARE = 0.85
const COLUMN_GAP = 10

/** Where a card sits: its column, and its lane (`null` on a board without lanes). */
type Cell = { group: string | null; lane: string | null }
type DatabaseSheet = { kind: 'views' } | { kind: 'filters' } | { kind: 'sorts' } | { kind: 'more' } | { kind: 'move'; row: Row; from: Cell } | { kind: 'templates' }
/** A board column or lane as the server counts it. */
type Group = Pick<BoardGroup, 'id' | 'option' | 'hidden'> & { count: number }

function boardGroup(property: LaneProperty, group: { key: string | null; hidden: boolean; count: number }): Group {
  return { id: group.key, option: options(property).find((option) => option.id === group.key) ?? null, hidden: group.hidden, count: group.count }
}

/**
 * `linkId` shows a linked view block's views instead of the database's own (spec 3.7); `initialView` opens one of them
 * (the view a page's card showed) instead of the last one chosen on this device. `hostId` is the page that shows the
 * linked view block.
 */
export function DatabaseView({ databaseId, linkId = '', hostId = '', initialView = null, header, notify }: {
  databaseId: string
  linkId?: string
  hostId?: string
  initialView?: string | null
  header: ReactElement
  notify: Notify
}) {
  const { client, workspaceId } = useOrbit()
  const queryClient = useQueryClient()
  const query = useDatabase(databaseId, linkId)
  // Relation values, filters and the CSV export show the related pages' titles.
  const ctx = withRelatedPages(useViewContext(), query.data)
  const readOnly = useWorkspaceReadOnly()
  // Spec D1: the database lock freezes its own views, the host page's lock a linked view's. Frozen views change locally.
  const hostLocked = useHostLocked(linkId ? hostId : '')
  const locked = linkId ? hostLocked : (query.data?.database.locked ?? true)
  const canEditViews = !locked && !readOnly
  const views = useViewDrafts(databaseId, linkId, canEditViews, notify)
  const createRow = useCreateRow(databaseId, notify, linkId)
  const updateValues = useUpdateValues(databaseId, notify, linkId)
  const sheet = useSheet<DatabaseSheet>()
  const [openRule, setOpenRule] = useState<number | 'add' | null>(null)
  const [search, setSearch] = useState('')
  const term = useDebounced(search, SEARCH_DELAY_MS)
  const [pins, setPins] = useState<Pin[]>([])
  const created = useCreatedRows(databaseId, query.data?.properties ?? NO_PROPERTIES)
  // A database over 5,000 rows refuses a query that needs every row, or asks to wait while it is indexed.
  const viewProblem = useViewProblem(databaseId)
  const [chosen, setChosen] = useState<string | null>(initialView)
  const storageKey = viewStorageKey(databaseId, linkId)

  useEffect(() => {
    void storage.get(storageKey).then((stored) => setChosen((current) => current ?? stored), () => {})
  }, [storageKey])

  const database = query.data
  if (!database) {
    return (
      <ScrollView contentContainerClassName="pb-8">
        {header}
        {query.isError ? <ErrorView error={query.error} onRetry={() => void query.refetch()} /> : <LoadingView />}
      </ScrollView>
    )
  }
  const view = pickView(database.views, chosen)
  if (!view) return null
  const draft = views.drafts[view.id]
  const config = repairConfig({ ...view, config: draft ?? view.config }, database.properties)
  const request = (part: { groups?: boolean; calculations?: boolean } = {}) => viewRequest(view, config, { linkId, search: term, timeZone: ctx.timeZone, ...part })
  const filtered = filterRules(config.filter).length > 0 || search.trim() !== ''
  // A new view config is a new query: the rows added under the old one are no longer pinned.
  const onConfig = (next: ViewConfig) => {
    setPins([])
    views.change(view.id, next)
  }

  const selectView = (viewId: string) => {
    setPins([])
    setChosen(viewId)
    void storage.set(storageKey, viewId).catch(() => {})
    sheet.close()
  }
  const templates = templatesOf(database)
  /**
   * A new row with the values the filter needs (and a board column's value), opened on its own page. It fills from
   * `templateId` (`null`: empty), by default the view's default template (spec P2 7.5).
   */
  const addRow = (values: Record<string, unknown> = {}, templateId: string | null = defaultTemplate(config, templates)?.id ?? null) => {
    const fill = newRowValues(config.filter, database.properties, ctx)
    createRow.mutate(
      { ...(fill.title ? { title: fill.title } : {}), values: { ...fill.values, ...values }, ...templateFill(templateId, ctx) },
      {
        onSuccess: (row) => {
          setPins((current) => [{ id: row.id, at: 'top' }, ...current])
          router.push(`/docs/${row.id}`)
        },
      },
    )
  }
  const clearFilters = () => {
    setSearch('')
    onConfig({ ...config, filter: EMPTY_FILTER })
  }
  const openFilters = (rule: number | 'add' | null) => {
    setOpenRule(rule)
    sheet.open({ kind: 'filters' })
  }

  const toolbar = (
    <>
      <Toolbar
        database={database}
        view={view}
        config={config}
        ctx={ctx}
        search={search}
        onSearch={setSearch}
        canAdd={!readOnly}
        adding={createRow.isPending}
        onAdd={() => addRow()}
        onAddLongPress={() => sheet.open({ kind: 'templates' })}
        onViews={() => sheet.open({ kind: 'views' })}
        onFilters={openFilters}
        onSorts={() => sheet.open({ kind: 'sorts' })}
        onMore={() => sheet.open({ kind: 'more' })}
        localOnly={draft !== undefined && !canEditViews}
        onReset={() => views.reset(view.id)}
      />
      {viewProblem ? (
        <Text accessibilityRole="alert" className="mx-4 pb-2 text-[13px] leading-[18px] text-muted-foreground">
          {viewProblem}
        </Text>
      ) : null}
    </>
  )
  const empty = <EmptyRows filtered={filtered} onClear={clearFilters} />
  const refresh = <PullRefresh onRefresh={() => queryClient.invalidateQueries({ queryKey: keys.database(workspaceId, databaseId) })} />
  const groupProperty = database.properties.find((property) => property.id === config.group_by)
  const lanePick = database.properties.find((property) => property.id === config.sub_group_by)
  const laneProperty = laneable(lanePick) ? lanePick : undefined
  const cellValues = (property: GroupProperty, cell: Cell) => ({ ...groupValues(property, cell.group), ...(laneProperty ? groupValues(laneProperty, cell.lane) : {}) })
  const open = sheet.sheet
  const moving = open?.kind === 'move' ? open.row : undefined
  /** Every row of the view, page after page, under its visible properties. */
  const exportCsv = async () => {
    const all = await fetchAllRows(client, workspaceId, databaseId, request())
    await shareViewCsv(database, { ...view, config }, all.map((row) => parseRow(row, database.properties)), ctx)
  }

  return (
    <ButtonPressContext.Provider value={{ databaseId, linkId, notify }}>
      {view.type === 'form' ? (
        <FormFill
          key={view.id}
          database={database}
          viewId={view.id}
          config={config}
          ctx={ctx}
          header={<>{header}<FormViewPicker view={view} onPress={() => sheet.open({ kind: 'views' })} /></>}
          canSubmit={!readOnly}
          editOnWeb={canEditViews}
        />
      ) : view.type === 'board' ? (
        <ScrollView contentContainerClassName="pb-8" keyboardShouldPersistTaps="handled" refreshControl={refresh}>
          {header}
          {toolbar}
          {groupable(groupProperty) ? (
            <Board
              key={view.id}
              database={database}
              config={config}
              request={request()}
              countsRequest={request({ groups: true })}
              pins={pins}
              created={created}
              property={groupProperty}
              laneProperty={laneProperty}
              ctx={ctx}
              canEdit={!readOnly}
              empty={filtered ? empty : null}
              onAdd={(cell) => addRow(cellValues(groupProperty, cell))}
              onMove={(row, from) => sheet.open({ kind: 'move', row, from })}
            />
          ) : (
            <View className="items-center gap-1 py-10 px-6">
              <Text className="text-[14px] text-muted-foreground">Choose a property to group by</Text>
              <Text className="text-[12px] text-muted-foreground text-center">A board groups its cards by a Status, Select, Multi-select or Person property.</Text>
              <View className="mt-2 flex-row flex-wrap justify-center gap-1.5">
                {database.properties.filter(groupable).map((choice) => (
                  <Button key={choice.id} label={choice.name} icon={PROPERTY_ICONS[choice.type]} variant="outline" size="sm" onPress={() => onConfig(withGroupBy(config, choice.id))} />
                ))}
              </View>
            </View>
          )}
        </ScrollView>
      ) : view.type === 'gallery' ? (
        <Gallery key={view.id} databaseId={databaseId} database={database} config={config} request={request()} pins={pins} created={created} ctx={ctx} header={<>{header}{toolbar}</>} empty={empty} refresh={refresh} />
      ) : view.type === 'timeline' ? (
        <TimelineList key={view.id} databaseId={databaseId} database={database} config={config} request={request()} pins={pins} created={created} ctx={ctx} header={<>{header}{toolbar}</>} empty={empty} refresh={refresh} />
      ) : view.type === 'calendar' ? (
        <Calendar
          key={view.id}
          databaseId={databaseId}
          database={database}
          config={config}
          request={request()}
          created={created}
          ctx={ctx}
          header={<>{header}{toolbar}</>}
          refresh={refresh}
          canAdd={!readOnly}
          onAdd={(values) => addRow(values)}
        />
      ) : (
        <RowList
          key={view.id}
          databaseId={databaseId}
          database={database}
          config={config}
          request={request()}
          footerRequest={request({ calculations: true })}
          pins={pins}
          created={created}
          ctx={ctx}
          header={<>{header}{toolbar}</>}
          empty={empty}
          refresh={refresh}
          allProperties={view.type === 'list'}
        />
      )}
      <Sheet visible={sheet.visible} title={sheetTitle(sheet.sheet, moving)} onClose={sheet.close} onDismiss={sheet.onDismiss}>
        {sheet.sheet?.kind === 'views' ? (
          <SheetList>
            {sortedViews(database.views).map((candidate) => (
              <SheetRow key={candidate.id} label={candidate.name} icon={VIEW_ICONS[candidate.type]} checked={candidate.id === view.id} onPress={() => selectView(candidate.id)} />
            ))}
            <SheetNote>Add, rename and set up views on the web.</SheetNote>
          </SheetList>
        ) : sheet.sheet?.kind === 'filters' ? (
          <FilterContent properties={database.properties} config={config} onConfig={onConfig} ctx={ctx} openRule={openRule} onOpenRule={setOpenRule} />
        ) : sheet.sheet?.kind === 'templates' ? (
          <SheetList>
            {templates.map((template) => (
              <SheetRow
                key={template.id}
                label={template.name}
                subtitle={template.id === config.default_template_id ? 'Default for this view' : undefined}
                icon="docs"
                onPress={() => {
                  sheet.close()
                  addRow({}, template.id)
                }}
              />
            ))}
            <SheetRow
              label="Empty"
              icon="plus"
              onPress={() => {
                sheet.close()
                addRow({}, null)
              }}
            />
            <SheetNote>Create and edit templates on the web.</SheetNote>
          </SheetList>
        ) : sheet.sheet?.kind === 'sorts' ? (
          <SortContent properties={database.properties} config={config} onConfig={onConfig} />
        ) : sheet.sheet?.kind === 'more' ? (
          <SheetList>
            <SheetRow
              label="Export view as CSV"
              icon="documentDownload"
              onPress={() => {
                sheet.closeThen(() => void exportCsv().catch(() => notify('Could not export the view.')))
              }}
            />
            <SheetNote>Import a CSV or merge one into this database on the web.</SheetNote>
          </SheetList>
        ) : open?.kind === 'move' && moving && groupable(groupProperty) ? (
          <MoveChoices
            key={moving.id}
            databaseId={databaseId}
            countsRequest={request({ groups: true })}
            property={groupProperty}
            laneProperty={laneProperty}
            config={config}
            ctx={ctx}
            from={open.from}
            onPick={(to) => {
              sheet.close()
              const values = { ...moveValues(moving, groupProperty, open.from.group, to.group), ...(laneProperty ? moveValues(moving, laneProperty, open.from.lane, to.lane) : {}) }
              if (Object.keys(values).length > 0) updateValues.mutate({ rowId: moving.id, values })
            }}
          />
        ) : null}
      </Sheet>
    </ButtonPressContext.Provider>
  )
}

function sheetTitle(sheet: DatabaseSheet | null, moving: Row | undefined): string {
  switch (sheet?.kind) {
    case 'views':
      return 'Views'
    case 'filters':
      return 'Filter'
    case 'sorts':
      return 'Sort'
    case 'more':
      return 'View options'
    case 'templates':
      return 'New row from'
    case 'move':
      return `Move “${moving?.title || 'Untitled'}” to…`
    case undefined:
      return ''
  }
}

function Toolbar(props: {
  database: Database
  view: View_
  config: ViewConfig
  ctx: ViewContext
  search: string
  onSearch: (text: string) => void
  canAdd: boolean
  adding: boolean
  onAdd: () => void
  /** Lists the templates (a long press on "+"). */
  onAddLongPress: () => void
  onViews: () => void
  onFilters: (rule: number | 'add' | null) => void
  onSorts: () => void
  onMore: () => void
  localOnly: boolean
  onReset: () => void
}) {
  const { database, view, config, ctx, search, onSearch } = props
  const { colors, scheme } = useTheme()
  const muted = alpha(colors.mutedForeground, 0.7)
  const byId = new Map(database.properties.map((property) => [property.id, property]))
  const count = filterRules(config.filter).length
  const rules = simpleRules(config.filter)
  return (
    <View className="px-3 gap-2 pb-2">
      <View className="flex-row items-center gap-1 border-b border-border pb-1.5">
        <Pressable accessibilityRole="button" accessibilityLabel={`View: ${view.name}`} onPress={props.onViews} className="h-8 flex-row items-center gap-1.5 px-2 rounded-md active:bg-muted shrink">
          <Icon name={VIEW_ICONS[view.type]} size={15} color={colors.foreground} />
          <Text numberOfLines={1} className="font-noto-medium text-[14px] shrink">
            {view.name}
          </Text>
          <Icon name="chevronDown" size={12} color={colors.mutedForeground} />
        </Pressable>
        <View className="flex-1" />
        <IconButton icon="filter" label={count > 0 ? `Filter, ${count}` : 'Filter'} color={count > 0 ? colors.primary : muted} onPress={() => props.onFilters(null)} />
        <IconButton icon="sort" label={config.sorts.length > 0 ? `Sort, ${config.sorts.length}` : 'Sort'} color={config.sorts.length > 0 ? colors.primary : muted} onPress={props.onSorts} />
        <IconButton icon="more" label="View options" color={muted} onPress={props.onMore} />
        {props.canAdd ? <IconButton icon="plus" label="New row" size={28} variant="primary" disabled={props.adding} onPress={props.onAdd} onLongPress={props.onAddLongPress} /> : null}
      </View>
      <View className="h-9 flex-row items-center gap-2 px-2.5 rounded-lg border border-input">
        <Icon name="search" size={15} color={colors.mutedForeground} />
        <TextInput
          value={search}
          onChangeText={onSearch}
          placeholder="Search"
          accessibilityLabel="Search rows"
          placeholderTextColor={colors.mutedForeground}
          selectionColor={colors.primary}
          keyboardAppearance={scheme}
          autoCorrect={false}
          autoCapitalize="none"
          returnKeyType="search"
          className="flex-1 font-noto text-[16px] leading-[22px] p-0 text-foreground"
        />
        {search ? <IconButton icon="close" label="Clear search" size={22} iconSize={13} color={muted} onPress={() => onSearch('')} /> : null}
      </View>
      {rules === null ? (
        <View accessibilityLabel="Filters" className="flex-row flex-wrap gap-1.5">
          <Pressable
            accessibilityRole="button"
            accessibilityLabel={advancedFilterLabel(count)}
            onPress={() => props.onFilters(null)}
            className="h-7 max-w-full flex-row items-center gap-1.5 px-2 rounded-md border border-border bg-background active:bg-muted"
          >
            <Icon name="filter" size={13} color={colors.primary} />
            <Text numberOfLines={1} className="text-[12px] shrink text-primary">
              {advancedFilterLabel(count)}
            </Text>
          </Pressable>
        </View>
      ) : rules.length > 0 ? (
        <View accessibilityLabel="Filters" className="flex-row flex-wrap gap-1.5">
          {rules.map((rule, index) => {
            const property = byId.get(rule.property_id)
            if (!property) return null
            const summary = ruleSummary(rule, property, ctx)
            return (
              <Pressable
                key={`${index}:${rule.property_id}`}
                accessibilityRole="button"
                accessibilityLabel={`${property.name} filter: ${summary}`}
                onPress={() => props.onFilters(index)}
                className="h-7 max-w-full flex-row items-center gap-1.5 px-2 rounded-md border border-border bg-background active:bg-muted"
              >
                <Icon name={PROPERTY_ICONS[property.type]} size={13} color={summary === 'All' ? colors.foreground : colors.primary} />
                <Text numberOfLines={1} className={`text-[12px] shrink ${summary === 'All' ? 'text-foreground' : 'text-primary'}`}>
                  <Text className="font-noto-medium text-[12px]">{property.name}:</Text> {summary}
                </Text>
              </Pressable>
            )
          })}
        </View>
      ) : null}
      {props.localOnly ? (
        <View accessibilityRole="text" className="flex-row items-center gap-1.5">
          <Text className="text-[12px] text-muted-foreground">Changes are only visible to you ·</Text>
          <Text accessibilityRole="button" onPress={props.onReset} className="font-noto-medium text-[12px] text-foreground underline">
            Reset
          </Text>
        </View>
      ) : null}
    </View>
  )
}

function EmptyRows({ filtered, onClear }: { filtered: boolean; onClear: () => void }) {
  return (
    <View className="items-center gap-2 py-10">
      <Text className="text-[14px] text-muted-foreground">{filtered ? 'No results' : 'No rows yet'}</Text>
      {filtered ? <Button label="Clear filters" variant="outline" size="sm" onPress={onClear} /> : null}
    </View>
  )
}

/**
 * A table or list view as a list: each row is its title and the visible properties that have a value (a table: the
 * first 3). The next page loads near the end; the summary is the server's, over every row of the view.
 */
function RowList({ databaseId, database, config, request, footerRequest, pins, created, ctx, header, empty, refresh, allProperties }: {
  databaseId: string
  database: Database
  config: ViewConfig
  request: ViewRequest
  footerRequest: ViewRequest
  pins: readonly Pin[]
  created: readonly Row[]
  ctx: ViewContext
  header: ReactElement
  empty: ReactElement
  refresh: ReactElement
  allProperties: boolean
}) {
  const pages = useRowPages(databaseId, { ...request, limit: PAGE_ROWS }, database.properties)
  const footer = useFirstPage(databaseId, Object.keys(config.calculations).length > 0 ? { ...footerRequest, limit: 1 } : null)
  const rows = windowRows(rowWindow(pages.data, pages.rows, pins, created, PAGE_ROWS))
  const rowCtx = withPageRelations(ctx, pages.data)
  const shown = listProperties(database.properties, config, allProperties ? Infinity : undefined)
  const summary = summaryLines(database.properties, config, footer.data?.calculations, ctx)
  return (
    <FlatList
      data={rows}
      keyExtractor={(row) => row.id}
      ListHeaderComponent={header}
      ListEmptyComponent={pages.query.isPending ? <PageLoader /> : empty}
      ListFooterComponent={
        <>
          {pages.query.isFetchingNextPage ? <PageLoader /> : null}
          {summary.length > 0 ? <Summary lines={summary} /> : null}
        </>
      }
      onEndReached={() => loadNext(pages.query)}
      onEndReachedThreshold={0.5}
      keyboardShouldPersistTaps="handled"
      contentContainerClassName="pb-8"
      refreshControl={refresh}
      renderItem={({ item }) => <ListRowItem row={item} properties={filledProperties(item, shown)} ctx={rowCtx} />}
    />
  )
}

/** The web footer's calculations, read only (spec P2 4.6). */
function Summary({ lines }: { lines: { id: string; text: string }[] }) {
  return (
    <View accessibilityLabel="Summary" className="mx-3 pt-4 px-1.5 gap-1">
      <Text className="font-noto-medium text-[12px] text-muted-foreground">Summary</Text>
      {lines.map((line) => (
        <Text key={line.id} className="text-[13px] text-foreground">
          {line.text}
        </Text>
      ))}
      <Text className="text-[12px] text-muted-foreground">To change a calculation, edit on the web.</Text>
    </View>
  )
}

function ListRowItem({ row, properties, ctx }: { row: Row; properties: Property[]; ctx: ViewContext }) {
  return (
    <Pressable accessibilityRole="link" accessibilityLabel={row.title || 'Untitled'} onPress={() => router.push(`/docs/${row.id}`)} className="mx-3 py-2.5 px-1.5 gap-1.5 border-b border-border active:bg-muted">
      <RowTitle row={row} />
      {properties.length > 0 ? (
        <View className="flex-row flex-wrap items-center gap-1.5">
          {properties.map((property) => (
            <CellValue key={property.id} property={property} row={row} ctx={ctx} chip />
          ))}
        </View>
      ) : null}
    </Pressable>
  )
}

/**
 * The board columns side by side, one screen wide each and snapping; hidden groups stay out. With sub-groups, a lane
 * picker at the top shows the columns of one lane at a time (spec P2 8.6). The first one-row request gives the column
 * and lane counts; each column then loads its own pages (`group`).
 */
function Board({ database, config, request, countsRequest, pins, created, property, laneProperty, ctx, canEdit, empty, onAdd, onMove }: {
  database: Database
  config: ViewConfig
  request: ViewRequest
  countsRequest: ViewRequest
  pins: readonly Pin[]
  created: readonly Row[]
  property: GroupProperty
  laneProperty: LaneProperty | undefined
  ctx: ViewContext
  canEdit: boolean
  /** Shown when no row matches (a filter or a search is on). */
  empty: ReactElement | null
  onAdd: (cell: Cell) => void
  onMove: (row: Row, from: Cell) => void
}) {
  const { width } = useWindowDimensions()
  const [picked, setPicked] = useState<{ id: string | null } | null>(null)
  const databaseId = database.database.id
  const counts = useFirstPage(databaseId, { ...countsRequest, limit: 1 }).data
  const columnWidth = Math.round(width * COLUMN_SHARE)
  const lanes = laneProperty ? (counts?.lanes ?? []).map((one) => ({ ...boardGroup(laneProperty, one), columns: one.columns })).filter((one) => !one.hidden) : []
  const lane = laneProperty ? (lanes.find((candidate) => picked !== null && candidate.id === picked.id) ?? lanes[0]) : undefined
  const groups = (counts?.groups ?? []).map((group) => boardGroup(property, group))
  const visible = groups
    .filter((group) => !group.hidden)
    .map((group) => (lane ? { ...group, count: lane.columns.find((column) => column.key === group.id)?.count ?? 0 } : group))
  const hidden = groups.length - visible.length
  const laneId = lane?.id ?? null
  const cardProperties = config.card_properties.flatMap((id) => database.properties.find((candidate) => candidate.id === id) ?? [])
  if (laneProperty && counts && !lane) return counts.total === 0 ? empty : null
  return (
    <>
      {laneProperty && lanes.length > 0 ? <LanePicker lanes={lanes} property={laneProperty} ctx={ctx} selected={laneId} onSelect={(id) => setPicked({ id })} /> : null}
      <ScrollView
        horizontal
        showsHorizontalScrollIndicator={false}
        snapToInterval={columnWidth + COLUMN_GAP}
        decelerationRate="fast"
        contentContainerStyle={{ paddingHorizontal: 12, gap: COLUMN_GAP }}
      >
        {visible.map((group) => (
          <Column
            key={JSON.stringify([group.id, laneId])}
            databaseId={databaseId}
            request={{ ...request, group: { key: group.id, ...(laneProperty ? { lane: laneId } : {}) }, limit: PAGE }}
            properties={database.properties}
            pins={pins}
            created={created}
            member={(row) => groupIdsOf(row, property).includes(group.id) && (!laneProperty || groupIdsOf(row, laneProperty).includes(laneId))}
            group={group}
            property={property}
            cardProperties={cardProperties}
            ctx={ctx}
            width={columnWidth}
            canEdit={canEdit}
            onAdd={() => onAdd({ group: group.id, lane: laneId })}
            onMove={(row) => onMove(row, { group: group.id, lane: laneId })}
          />
        ))}
      </ScrollView>
      {hidden > 0 ? <Text className="text-[12px] px-4 pt-3 text-muted-foreground">{hidden === 1 ? '1 hidden group' : `${hidden} hidden groups`}. Show them on the web.</Text> : null}
      {counts?.total === 0 ? empty : null}
    </>
  )
}

/** The lanes as a row of chips, each with its card count; the chosen one is the lane the columns show. */
function LanePicker({ lanes, property, ctx, selected, onSelect }: {
  lanes: Group[]
  property: LaneProperty
  ctx: ViewContext
  selected: string | null
  onSelect: (id: string | null) => void
}) {
  return (
    <ScrollView horizontal showsHorizontalScrollIndicator={false} contentContainerStyle={{ paddingHorizontal: 12, paddingBottom: 10, gap: 6 }}>
      {lanes.map((lane) => {
        const active = lane.id === selected
        return (
          <Pressable
            key={lane.id ?? 'none'}
            accessibilityRole="button"
            accessibilityLabel={`${groupName(property, lane, ctx.members)}, ${lane.count}`}
            accessibilityState={{ selected: active }}
            onPress={() => onSelect(lane.id)}
            className={`h-8 flex-row items-center gap-1.5 rounded-full border px-3 ${active ? 'border-primary bg-primary/10' : 'border-border active:bg-muted'}`}
          >
            <GroupLabel property={property} group={lane} ctx={ctx} />
            <Text className="text-[12px] text-muted-foreground">{lane.count}</Text>
          </Pressable>
        )
      })}
    </ScrollView>
  )
}

/** A group's label: its option pill, its member, a checkbox, or "No <property>". */
function GroupLabel({ property, group, ctx }: { property: LaneProperty; group: Pick<BoardGroup, 'id' | 'option'>; ctx: ViewContext }) {
  const { colors } = useTheme()
  if (group.id === null) return <Text className="text-[13px] text-muted-foreground">No {property.name}</Text>
  switch (property.type) {
    case 'person': {
      const name = ctx.members.get(group.id)
      return (
        <View className="flex-row items-center gap-1.5 min-w-0">
          <Avatar id={group.id} name={name ?? '?'} size={18} />
          <Text numberOfLines={1} className="text-[13px] text-foreground shrink">{name ?? 'Former member'}</Text>
        </View>
      )
    }
    case 'checkbox':
      return (
        <View className="flex-row items-center gap-1.5">
          <Icon name={group.id === 'true' ? 'checkSquare' : 'square'} size={15} color={colors.mutedForeground} />
          <Text className="text-[13px] text-foreground">{groupName(property, group, ctx.members)}</Text>
        </View>
      )
    default:
      return <OptionPill property={property} id={group.id} />
  }
}

/** A column (in the selected lane): its own pages of the view's query; cards added to it here stay at its top. */
function Column({ databaseId, request, properties, pins, created, member, group, property, cardProperties, ctx, width, canEdit, onAdd, onMove }: {
  databaseId: string
  request: RowsRequest
  properties: readonly Property[]
  pins: readonly Pin[]
  created: readonly Row[]
  /** Whether a row belongs in this column (and lane): a pinned row shows only where it belongs. */
  member: (row: Row) => boolean
  group: Group
  property: GroupProperty
  cardProperties: Property[]
  ctx: ViewContext
  width: number
  canEdit: boolean
  onAdd: () => void
  onMove: (row: Row) => void
}) {
  const { colors } = useTheme()
  const pages = useRowPages(databaseId, request, properties)
  const known = new Map([...created, ...pages.rows].map((row) => [row.id, row]))
  const cellPins = pins.filter((pin) => {
    const row = known.get(pin.id)
    return row !== undefined && member(row)
  })
  const window = rowWindow(pages.data, pages.rows, cellPins, created, PAGE)
  const rows = windowRows(window)
  const cardCtx = withPageRelations(ctx, pages.data)
  const name = groupName(property, group, ctx.members)
  return (
    <View accessibilityLabel={name} className="rounded-lg bg-muted/40 p-2 gap-2" style={{ width }}>
      <View className="h-7 flex-row items-center gap-2 px-1">
        <GroupLabel property={property} group={group} ctx={ctx} />
        <Text className="text-[12px] text-muted-foreground">{pages.data ? window.count : group.count}</Text>
        <View className="flex-1" />
        {canEdit ? <IconButton icon="plus" label={`Add a card to ${name}`} size={24} iconSize={14} color={colors.mutedForeground} onPress={onAdd} /> : null}
      </View>
      {rows.map((row) => (
        <Card key={row.id} row={row} properties={cardProperties} ctx={cardCtx} onMove={canEdit ? () => onMove(row) : undefined} />
      ))}
      {pages.query.isPending ? <PageLoader /> : null}
      {window.hasNext ? (
        <Button
          label={`Show ${Math.min(PAGE, window.count - rows.length)} more`}
          variant="ghost"
          size="sm"
          muted
          loading={pages.query.isFetchingNextPage}
          onPress={() => loadNext(pages.query)}
        />
      ) : null}
    </View>
  )
}

/** A card: the title, then each card property that has a value. A long press offers "Move to…". */
function Card({ row, properties, ctx, onMove }: { row: Row; properties: Property[]; ctx: ViewContext; onMove?: () => void }) {
  const filled = filledProperties(row, properties)
  return (
    <Pressable
      accessibilityRole="link"
      accessibilityLabel={row.title || 'Untitled'}
      accessibilityHint={onMove ? 'Long press to move it to another group' : undefined}
      onPress={() => router.push(`/docs/${row.id}`)}
      onLongPress={onMove}
      className="gap-1.5 rounded-md border border-border bg-card px-2.5 py-2 active:bg-muted"
    >
      <RowTitle row={row} />
      {filled.map((property) => (
        <CellValue key={property.id} property={property} row={row} ctx={ctx} chip />
      ))}
    </Pressable>
  )
}

/**
 * "Move to…": the board's visible columns, and with sub-groups its lanes. A lane pick only selects it (the card's lane
 * at first); a column pick moves the card to that column in the selected lane, both values in one request. A card
 * with several people or options swaps the column it was opened from (`moveValues`).
 */
function MoveChoices({ databaseId, countsRequest, property, laneProperty, config, ctx, from, onPick }: {
  databaseId: string
  /** The board's counts request: its groups are the columns and lanes to offer. */
  countsRequest: ViewRequest
  property: GroupProperty
  laneProperty: LaneProperty | undefined
  config: ViewConfig
  ctx: ViewContext
  from: Cell
  onPick: (to: Cell) => void
}) {
  const [lane, setLane] = useState(from.lane)
  const counts = useFirstPage(databaseId, { ...countsRequest, limit: 1 }).data
  const every = { ...config, hide_empty_groups: false }
  const columns = moveTargets(counts?.groups ?? [], groupRows([], property, every, ctx.members))
  const lanes = laneProperty ? moveTargets(counts?.lanes ?? [], laneRows([], property, laneProperty, every, ctx.members)) : []
  const choice = (owner: LaneProperty, group: BoardGroup, checked: boolean, onPress: () => void) => (
    <ChoiceRow key={group.id ?? 'none'} label={groupName(owner, group, ctx.members)} checked={checked} onPress={onPress}>
      <GroupLabel property={owner} group={group} ctx={ctx} />
    </ChoiceRow>
  )
  return (
    <SheetList>
      {laneProperty ? (
        <>
          <SheetNote>{laneProperty.name}</SheetNote>
          {lanes.map((candidate) => choice(laneProperty, candidate, candidate.id === lane, () => setLane(candidate.id)))}
          <SheetNote>{property.name}</SheetNote>
        </>
      ) : null}
      {columns.map((group) => {
        const here = group.id === from.group && lane === from.lane
        return choice(property, group, group.id === from.group, () => (here ? undefined : onPick({ group: group.id, lane })))
      })}
    </SheetList>
  )
}
