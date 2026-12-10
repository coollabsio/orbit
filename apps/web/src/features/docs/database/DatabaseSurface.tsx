import { useEffect, useRef, useState, type ReactNode } from 'react'
import { createPortal } from 'react-dom'
import { useNavigate, useSearchParams } from 'react-router'
import { Button } from '@/components/ui/button'
import { repairConfig } from '@orbit/database/view'
import { EMPTY_FILTER, filterRules } from '@orbit/database/filter'
import { appendChild } from '@orbit/database/filterTree'
import { filterable, newRule, simpleRules } from '@orbit/database/meta'
import { withRelatedPages } from '@orbit/database/relations'
import { newRowValues } from '@orbit/database/newRow'
import { defaultTemplate, templateFill, templatesOf } from '@orbit/database/templates'
import type { Database, DatabaseView, Property, ViewConfig } from '@orbit/database/types'
import { MAX_PAGES, PAGE_ROWS, queryConfig, relatedPagesOf, rowWindow, windowRows, type Pin, type RowsRequest } from '@orbit/database/pages'
import { parseRow } from '@orbit/database/values'
import { useDebouncedValue } from '@/lib/useDebouncedValue'
import { useCreateRow, useTrashRows, useUpdateView } from './api'
import { fetchAllRows, loadPage, useCreatedRows, useFirstPage, useRowPages, useViewProblem } from './rowsApi'
import { DatabaseEnvContext, type DatabaseEnv } from './context'
import { DatabaseBoard, type NewCard } from './DatabaseBoard'
import { DatabaseCalendar } from './DatabaseCalendar'
import { DatabaseGallery } from './DatabaseGallery'
import { DatabaseTimeline } from './DatabaseTimeline'
import { DatabaseList } from './DatabaseList'
import { DatabaseTable } from './DatabaseTable'
import { RowPeek } from './RowPeek'
import { FilterBar } from './FilterBar'
import { ViewTabs } from './ViewTabs'
import { DatabaseFormView } from './DatabaseForm'
import { formConfig } from '@orbit/database/form'
import { ViewToolbar } from './ViewToolbar'
import { downloadViewCsv } from './csvExport'

const SAVE_DELAY_MS = 500
/** The search waits for typing to pause before it queries (spec 4.4). */
const SEARCH_DELAY_MS = 250
/** The URL parameter that names the database block whose row the peek shows (blocks only; the full page has one). */
const PEEK_BLOCK_PARAM = 'row_block'

/** The parts a host lays out: the view tabs, toolbar and filter bar, then the table or board. */
export interface SurfaceParts {
  controls: ReactNode
  content: ReactNode
  board: boolean
}

interface DatabaseSurfaceProps {
  database: Database
  /** The views shown: the database's own, or a linked view block's. */
  views: DatabaseView[]
  env: DatabaseEnv
  /** The database page's lock (the toolbar's lock switch). */
  locked: boolean
  /** Where the selected view is remembered on this device. */
  viewKey: string
  /** The full page: the selected view is also in `?view=`, and the table is virtualized in `scrollElement`. */
  page?: { scrollElement: HTMLElement | null }
  /**
   * A database block: its id (for the row peek in the URL), its page, the rows it shows before "Load more" and where its
   * row peek renders (the host page's right pane, outside the editor). `rowsAsPages`: the host page is itself in a
   * peek, so rows open as full pages (Back returns to the peek). `linkedView`: the view a link to the block named.
   */
  block?: { id: string; hostPageId: string; rowLimit: number; peekContainer: HTMLElement | null; rowsAsPages: boolean; linkedView: string | null }
  layout: (parts: SurfaceParts) => ReactNode
}

function readStoredView(key: string): string | null {
  try {
    return localStorage.getItem(key)
  } catch {
    return null
  }
}

/**
 * The view state of a database (spec 7.1), for its full page and for database blocks in pages: the selected view, view
 * config drafts (saved for everyone after 500 ms, or kept local for viewers who cannot change the view), the search, the
 * rows added since the view last changed and the row peek (`?row=`).
 */
export function DatabaseSurface({ database, views: unsorted, env: baseEnv, locked, viewKey, page, block, layout }: DatabaseSurfaceProps) {
  const { canEditViews, canEditValues, workspaceId, databaseId, linkId } = baseEnv
  const updateView = useUpdateView(workspaceId, databaseId, linkId)
  const createRow = useCreateRow(workspaceId, databaseId)
  const trashRows = useTrashRows(workspaceId, databaseId)
  const [searchParams, setSearchParams] = useSearchParams()
  const navigate = useNavigate()
  const [drafts, setDrafts] = useState<Readonly<Record<string, ViewConfig>>>({})
  const [search, setSearch] = useState('')
  const term = useDebouncedValue(search, SEARCH_DELAY_MS).trim()
  const [pins, setPins] = useState<Pin[]>([])
  /** The table's checked rows. */
  const [selected, setSelected] = useState<ReadonlySet<string>>(new Set())
  const [openRule, setOpenRule] = useState<number | null>(null)
  const [advancedFilter, setAdvancedFilter] = useState(false)
  const [editRowId, setEditRowId] = useState<string | null>(null)
  /** A row created from "New": the peek focuses its title. */
  const [focusRowId, setFocusRowId] = useState<string | null>(null)
  const [selectedView, setSelectedView] = useState(() => block?.linkedView ?? readStoredView(viewKey))
  const rowLimit = block?.rowLimit ?? PAGE_ROWS

  // View configs wait 500 ms, then save for everyone (spec D1). Leaving saves at once.
  const pending = useRef(new Map<string, { config: ViewConfig; timer: ReturnType<typeof setTimeout> }>())
  const saveView = (viewId: string) => {
    const entry = pending.current.get(viewId)
    if (!entry) return
    clearTimeout(entry.timer)
    pending.current.delete(viewId)
    updateView.mutate(
      { viewId, body: { config: entry.config } },
      { onSettled: () => setDrafts((current) => (current[viewId] === entry.config ? omit(current, viewId) : current)) },
    )
  }
  const saveRef = useRef(saveView)
  useEffect(() => {
    saveRef.current = saveView
  })
  useEffect(() => {
    const queued = pending.current
    return () => {
      for (const viewId of [...queued.keys()]) saveRef.current(viewId)
    }
  }, [])

  const peekParam = searchParams.get('row')
  const peekRowId = peekParam && (!block || searchParams.get(PEEK_BLOCK_PARAM) === block.id) ? peekParam : null
  /**
   * The side peek is in the URL (`?row=`, next to `?view=`): Back closes it and a link reopens it. Another row while a
   * peek is open (from this view or another block in the page) replaces the entry, so Back still closes the peek.
   */
  const setPeekRow = (rowId: string | null) => {
    if (rowId === peekRowId) return
    if (rowId && block?.rowsAsPages) return void navigate(`/docs/${rowId}`)
    setSearchParams(
      (current) => {
        const next = new URLSearchParams(current)
        if (rowId) next.set('row', rowId)
        else next.delete('row')
        if (block && rowId) next.set(PEEK_BLOCK_PARAM, block.id)
        else next.delete(PEEK_BLOCK_PARAM)
        return next
      },
      { replace: rowId !== null && peekParam !== null },
    )
  }

  const views = [...unsorted].sort((a, b) => a.position - b.position)
  const requested = (page ? searchParams.get('view') : null) ?? selectedView
  const view = views.find((candidate) => candidate.id === requested) ?? views[0]
  const draft = view ? drafts[view.id] : undefined
  const config = view ? repairConfig({ ...view, config: draft ?? view.config }, database.properties) : null
  // A table, list or gallery pages through its rows: the full page scrolls through 100-row pages, a block shows its
  // first rows and "Load more" adds as many.
  const paged = view?.type === 'table' || view?.type === 'list' || view?.type === 'gallery'
  const pageLimit = block ? rowLimit : PAGE_ROWS
  const query = (part: { calculations?: boolean; groups?: boolean } = {}): Omit<RowsRequest, 'limit'> | null =>
    view && config
      ? {
          view_id: view.id,
          ...(linkId ? { link_id: linkId } : {}),
          config: queryConfig(config, { search: term, ...part }),
          ...(term ? { search: term } : {}),
          tz: baseEnv.ctx.timeZone,
        }
      : null
  const rowsQuery = query()
  const rowPages = useRowPages(workspaceId, databaseId, paged && rowsQuery ? { ...rowsQuery, limit: pageLimit } : null, database.properties, {
    maxPages: page ? MAX_PAGES : undefined,
  })
  const footerQuery = query({ calculations: true })
  const calculations = useFirstPage(
    workspaceId,
    databaseId,
    view?.type === 'table' && config && Object.keys(config.calculations).length > 0 && footerQuery ? { ...footerQuery, limit: 1 } : null,
  ).data?.calculations ?? undefined
  // A board's first request gives its column and lane counts; each column then loads its own pages.
  const boardQuery = query({ groups: true })
  const counts = useFirstPage(workspaceId, databaseId, view?.type === 'board' && boardQuery ? { ...boardQuery, limit: 1 } : null).data
  const created = useCreatedRows(workspaceId, databaseId, database.properties)
  // A database over 5,000 rows refuses a query that needs every row, or asks to wait while it is indexed.
  const viewProblem = useViewProblem(workspaceId, databaseId)
  // Relation cells, filters and the CSV export show the related pages' titles: the database's and the loaded rows'.
  const env: DatabaseEnv = {
    ...baseEnv,
    ctx: withRelatedPages(baseEnv.ctx, { related_pages: { ...database.related_pages, ...relatedPagesOf(rowPages.data) } }),
    openRow: (rowId) => setPeekRow(rowId),
  }
  const { ctx } = env
  if (!view || !config) return null
  const templates = templatesOf(database)
  const board = view.type === 'board'
  const window = rowWindow(rowPages.data, rowPages.rows, pins, created, pageLimit)
  // The loaded rows in the view's order (the peek's previous and next); a board, calendar or timeline loads its own.
  const rows = paged ? windowRows(window) : []
  const loadRows = (which: 'next' | 'previous' | null) => loadPage(rowPages.query, which)
  const selectedRows = view.type === 'table' ? rows.filter((row) => selected.has(row.id)) : []

  const selectView = (viewId: string) => {
    try {
      localStorage.setItem(viewKey, viewId)
    } catch {
      // private mode: the URL (full page) or the state still holds the view
    }
    setSelectedView(viewId)
    if (page) {
      setSearchParams(
        (current) => {
          const next = new URLSearchParams(current)
          next.set('view', viewId)
          return next
        },
        { replace: true },
      )
    }
    setPins([])
    setOpenRule(null)
    setAdvancedFilter(false)
    setSelected(new Set())
  }
  const changeConfig = (next: ViewConfig) => {
    setDrafts((current) => ({ ...current, [view.id]: next }))
    setPins([])
    if (!canEditViews) return
    const queued = pending.current.get(view.id)
    if (queued) clearTimeout(queued.timer)
    const viewId = view.id
    pending.current.set(viewId, { config: next, timer: setTimeout(() => saveRef.current(viewId), SAVE_DELAY_MS) })
  }
  /** A rule at the end of the filter: a chip opens its editor, an advanced filter its popover. */
  const addFilter = (property: Property) => {
    const rules = simpleRules(config.filter)
    changeConfig({ ...config, filter: appendChild(config.filter, [], newRule(property)) })
    if (rules && !advancedFilter) setOpenRule(rules.length)
    else setAdvancedFilter(true)
  }
  /**
   * A new row with the values the filter needs; a board card also gets its column's value and place. "New" in the
   * toolbar opens it in the peek; the others edit its title in place, so typing rows stays fast.
   */
  /** `templateId` fills the row from a template (`null`: empty); the view's default template when absent (spec P2 7.4). */
  const addRow = (at: Pin['at'], card?: Omit<NewCard, 'at'>, open: 'inline' | 'peek' = 'inline', templateId?: string | null) => {
    const fill = newRowValues(config.filter, database.properties, ctx)
    const after = card && 'after' in card ? card.after : at === 'top' ? null : undefined
    const template = templateId === undefined ? (defaultTemplate(config, templates)?.id ?? null) : templateId
    createRow.mutate(
      {
        ...(fill.title ? { title: fill.title } : {}),
        values: { ...fill.values, ...card?.values },
        ...(after !== undefined ? { after_row_id: after } : {}),
        ...templateFill(template, ctx),
      },
      {
        onSuccess: (row) => {
          setPins((current) => (at === 'top' ? [{ id: row.id, at }, ...current] : [...current, { id: row.id, at }]))
          if (open === 'inline') return setEditRowId(row.id)
          setFocusRowId(row.id)
          setPeekRow(row.id)
        },
      },
    )
  }
  const filtered = filterRules(config.filter).length > 0 || search.trim() !== ''
  /** Every row of the view, page after page, under its visible properties. */
  const exportCsv = async () => {
    const all = rowsQuery ? await fetchAllRows(workspaceId, databaseId, { ...rowsQuery, limit: 200 }) : []
    downloadViewCsv(database, { ...view, config }, all.map((row) => parseRow(row, database.properties)), ctx)
  }
  const clearFilters = () => {
    setSearch('')
    changeConfig({ ...config, filter: EMPTY_FILTER })
  }

  const controls = (
    <>
      {/* The toolbar fits the width it has (a block in a narrow page, a page next to a peek): narrow rows hide its labels,
          and on a phone the tabs take a row of their own above it. */}
      <div className="@container/controls flex flex-wrap items-center gap-x-2 gap-y-1 border-b border-border pb-1">
        <ViewTabs views={views} activeId={view.id} onSelect={selectView} />
        {/* Checked rows replace the toolbar: a bar above the table would be clipped by a block's scroller. */}
        {selectedRows.length > 0 ? (
          <div role="toolbar" aria-label="Selected rows" className="ml-auto flex h-7 shrink-0 items-center gap-1 text-sm">
            <span className="px-1 text-primary tabular-nums">{selectedRows.length} selected</span>
            {canEditValues ? (
              <Button
                type="button"
                variant="ghost"
                size="sm"
                className="text-destructive hover:text-destructive"
                disabled={trashRows.isPending}
                onClick={() => {
                  trashRows.trash(selectedRows)
                  setSelected(new Set())
                }}
              >
                Delete
              </Button>
            ) : null}
            <Button type="button" variant="ghost" size="sm" onClick={() => setSelected(new Set())}>
              Clear
            </Button>
          </div>
        ) : (
          <ViewToolbar
            properties={database.properties}
            config={config}
            onConfig={changeConfig}
            onAddFilter={addFilter}
            onAdvancedFilter={() => setAdvancedFilter(true)}
            search={search}
            onSearch={setSearch}
            locked={locked}
            viewType={view.type}
            onNew={(templateId) => addRow('top', undefined, 'peek', templateId)}
            templates={templates}
            onEditTemplate={setPeekRow}
            onExportCsv={() => void exportCsv()}
            viewLink={
              // A linked view block's views live in its page only: the link opens that block.
              block && linkId ? `/docs/${block.hostPageId}?block=${block.id}&view=${view.id}` : `/docs/${databaseId}?view=${view.id}`
            }
          />
        )}
      </div>
      {draft && !canEditViews ? (
        <div role="status" className="flex items-center gap-1.5 py-1.5 text-xs text-muted-foreground">
          Changes are only visible to you
          <span aria-hidden="true">·</span>
          <Button type="button" variant="link" size="xs" className="h-auto px-0 text-xs" onClick={() => setDrafts((current) => omit(current, view.id))}>
            Reset
          </Button>
        </div>
      ) : null}
      <FilterBar
        properties={database.properties.filter((property) => filterable(property.type))}
        config={config}
        onConfig={changeConfig}
        openRule={openRule}
        onOpenRule={setOpenRule}
        advanced={advancedFilter}
        onAdvanced={setAdvancedFilter}
      />
      {viewProblem ? (
        <p role="status" className="py-1.5 text-xs text-muted-foreground">
          {viewProblem}
        </p>
      ) : null}
    </>
  )
  const loadMore =
    block && window.hasNext ? (
      <Button type="button" variant="ghost" size="sm" className="mt-1 text-muted-foreground" disabled={rowPages.query.isFetchingNextPage} onClick={() => loadRows('next')}>
        Load more
      </Button>
    ) : null
  const content = view.type === 'gallery' ? (
    <>
      <DatabaseGallery
        key={view.id}
        database={database}
        config={config}
        window={window}
        loading={rowPages.query.isPending}
        onLoad={loadRows}
        scrollElement={page?.scrollElement ?? null}
        onAddRow={() => addRow('bottom', undefined, 'peek')}
        onOpenRow={(rowId) => setPeekRow(rowId)}
        filtered={filtered}
        onClearFilters={clearFilters}
      />
      {loadMore}
    </>
  ) : view.type === 'timeline' ? (
    <DatabaseTimeline
      key={view.id}
      database={database}
      config={config}
      request={rowsQuery}
      created={created}
      onConfig={changeConfig}
      onAddRow={() => addRow('bottom', undefined, 'peek')}
      onOpenRow={(rowId) => setPeekRow(rowId)}
      filtered={filtered}
      onClearFilters={clearFilters}
      page={!!page}
    />
  ) : view.type === 'list' ? (
    <>
      <DatabaseList
        key={view.id}
        database={database}
        config={config}
        window={window}
        loading={rowPages.query.isPending}
        onLoad={loadRows}
        scrollElement={page?.scrollElement ?? null}
        onAddRow={() => addRow('bottom', undefined, 'peek')}
        onOpenRow={(rowId) => setPeekRow(rowId)}
        filtered={filtered}
        onClearFilters={clearFilters}
      />
      {loadMore}
    </>
  ) : view.type === 'calendar' ? (
    <DatabaseCalendar
      key={view.id}
      database={database}
      config={config}
      request={rowsQuery}
      created={created}
      onConfig={changeConfig}
      onAddRow={(values) => addRow('bottom', { values }, 'peek')}
      onOpenRow={(rowId) => setPeekRow(rowId)}
    />
  ) : board ? (
    <DatabaseBoard
      key={view.id}
      database={database}
      config={config}
      counts={counts}
      request={rowsQuery}
      pins={pins}
      created={created}
      onConfig={changeConfig}
      onAddCard={({ at, ...card }) => addRow(at, card)}
      onOpenRow={(rowId) => setPeekRow(rowId)}
      filtered={filtered}
      onClearFilters={clearFilters}
      editRowId={editRowId}
      onEditRowShown={() => setEditRowId(null)}
      pageSize={block?.rowLimit}
      viewId={view.id}
    />
  ) : (
    <>
      <DatabaseTable
        key={view.id}
        database={database}
        config={config}
        window={window}
        loading={rowPages.query.isPending}
        onLoad={loadRows}
        calculations={calculations}
        scrollElement={page?.scrollElement ?? null}
        onConfig={changeConfig}
        onFilter={(propertyId) => {
          const property = database.properties.find((candidate) => candidate.id === propertyId)
          if (property) addFilter(property)
        }}
        onAddRow={() => addRow('bottom')}
        onOpenRow={(rowId) => setPeekRow(rowId)}
        filtered={filtered}
        onClearFilters={clearFilters}
        editRowId={editRowId}
        onEditRowShown={() => setEditRowId(null)}
        selected={selected}
        onSelect={setSelected}
      />
      {loadMore}
    </>
  )

  // A form view has no filter, sort or rows to show: its tabs, then the builder or the form (spec P3 18.2).
  const formParts: SurfaceParts | null =
    view.type === 'form'
      ? {
          controls: (
            <div className="flex items-center gap-2 border-b border-border pb-1">
              <ViewTabs views={views} activeId={view.id} onSelect={selectView} />
            </div>
          ),
          content: (
            <DatabaseFormView
              key={view.id}
              database={database}
              viewId={view.id}
              form={formConfig(config, database.properties)}
              onForm={canEditViews ? (form) => changeConfig({ ...config, form }) : undefined}
            />
          ),
          board: false,
        }
      : null

  const peek = peekRowId ? (
    <RowPeek
      workspaceId={workspaceId}
      databaseId={databaseId}
      rowId={peekRowId}
      viewId={view.id}
      order={rows.map((row) => row.id)}
      focusTitle={focusRowId === peekRowId}
      onShowRow={setPeekRow}
      onClose={() => setPeekRow(null)}
    />
  ) : null

  return (
    <DatabaseEnvContext.Provider value={env}>
      {layout(formParts ?? { controls, content, board })}
      {block ? block.peekContainer && createPortal(peek, block.peekContainer) : peek}
    </DatabaseEnvContext.Provider>
  )
}

function omit<T>(record: Readonly<Record<string, T>>, key: string): Record<string, T> {
  const { [key]: _removed, ...rest } = record
  return rest
}
