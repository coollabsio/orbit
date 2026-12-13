import { ArrowDown, ArrowUp, Setting4 } from 'reicon-react'
import { Button } from '@/components/ui/button'
import { Dialog, DialogContent, DialogFooter, DialogHeader, DialogTitle, DialogTrigger } from '@/components/ui/dialog'
import { Switch } from '@/components/ui/switch'
import { ToggleGroup, ToggleGroupItem } from '@/components/ui/toggle-group'
import { InfoTip } from '@/components/common/InfoTip'
import { Select, SelectContent, SelectItem, SelectTrigger, SelectValue } from '@/components/ui/select'
import { DEFAULT_HOME_LAYOUT, HOME_SECTION_LABELS, START_PAGE_LABELS, moveSection, type HomeLayout, type HomeSection, type HomeSectionId, type StartPage } from '../homeLayout'

/** Sets the page Orbit opens on (for the user, or for this device only), shows, hides and orders the Home sections,
 *  and sets one or two columns. Each change saves at once. */
export function CustomizeHomeDialog({ layout, loaded, failed, onRetry, sections, listed, onChange, startChoices, start, deviceStart, onDeviceStartChange }: {
  layout: HomeLayout
  /** The user's layout came from the server. Until then only this device's start page can change. */
  loaded: boolean
  /** The layout did not load. */
  failed: boolean
  onRetry: () => void
  /** Every section in display order (resolveSections). */
  sections: HomeSection[]
  /** The sections this page can show; the others keep their place but are not listed. */
  listed: (id: string) => id is HomeSectionId
  onChange: (layout: HomeLayout) => void
  /** The start pages this build can open. */
  startChoices: readonly StartPage[]
  /** The page Orbit opens on here (startPageOf). */
  start: StartPage
  /** This device's own start page; `null` follows the user's. */
  deviceStart: string | null
  onDeviceStartChange: (page: string | null) => void
}) {
  const deviceOnly = deviceStart !== null
  const setStart = (page: StartPage) => (deviceOnly ? onDeviceStartChange(page) : onChange({ ...layout, start_page: page }))
  const startItems = startChoices.map((page) => ({ value: page, label: START_PAGE_LABELS[page] }))
  const rows = sections.filter((section): section is HomeSection & { id: HomeSectionId } => listed(section.id))
  const setSections = (next: HomeSection[]) => onChange({ ...layout, sections: next })
  return (
    <Dialog>
      <DialogTrigger render={<Button variant="ghost" aria-label="Customize Home" />}>
        <Setting4 />
        <span className="max-[599px]:hidden">Customize</span>
      </DialogTrigger>
      <DialogContent>
        <DialogHeader>
          <DialogTitle>Customize Home</DialogTitle>
        </DialogHeader>
        {loaded ? null : (
          <div className="flex items-center justify-between gap-3 text-[0.8125rem] text-muted-foreground">
            {failed ? 'Could not load your Home settings.' : 'Loading your Home settings…'}
            {failed ? <Button variant="outline" size="sm" onClick={onRetry}>Retry</Button> : null}
          </div>
        )}
        <div className="flex items-center justify-between gap-3">
          <span className="flex items-center gap-1.5 text-[0.8125rem] font-medium">
            Open Orbit on <InfoTip text="The page Orbit shows when you open it. A link to another page still opens that page." />
          </span>
          <Select items={startItems} value={start} disabled={!deviceOnly && !loaded} onValueChange={(value) => setStart(value as StartPage)}>
            <SelectTrigger size="sm" aria-label="Open Orbit on" className="w-32">
              <SelectValue />
            </SelectTrigger>
            <SelectContent>
              {startItems.map((item) => <SelectItem key={item.value} value={item.value}>{item.label}</SelectItem>)}
            </SelectContent>
          </Select>
        </div>
        <div className="flex items-center justify-between gap-3">
          <span className="flex items-center gap-1.5 text-[0.8125rem] font-medium">
            Only on this device <InfoTip text="Off: every browser and the mobile app open on the same page. On: this browser keeps its own choice." />
          </span>
          <Switch
            aria-label="Only on this device"
            checked={deviceOnly}
            // turning it off saves the user's start page
            disabled={deviceOnly && !loaded}
            onCheckedChange={(checked) => {
              if (checked) onDeviceStartChange(start)
              else {
                // the device's page becomes the user's page on every device
                onDeviceStartChange(null)
                onChange({ ...layout, start_page: start })
              }
            }}
          />
        </div>
        <div className="flex items-center justify-between gap-3">
          <span className="flex items-center gap-1.5 text-[0.8125rem] font-medium">
            Columns <InfoTip text="On a narrow screen, Home always shows one column." />
          </span>
          <ToggleGroup
            aria-label="Columns"
            variant="outline"
            size="sm"
            spacing={0}
            value={[String(layout.columns)]}
            disabled={!loaded}
            onValueChange={(value: string[]) => {
              // pressing the active choice again empties the group: keep the columns
              if (value[0]) onChange({ ...layout, columns: Number(value[0]) })
            }}
          >
            <ToggleGroupItem value="1">One</ToggleGroupItem>
            <ToggleGroupItem value="2">Two</ToggleGroupItem>
          </ToggleGroup>
        </div>
        <ul aria-label="Sections" className="flex flex-col rounded-lg shadow-[0_0_0_1px_var(--border)]">
          {rows.map((section, index) => (
            <li key={section.id} className="flex min-h-10 items-center gap-2.5 border-b px-3 py-1 last:border-b-0">
              <Switch
                aria-label={`Show ${HOME_SECTION_LABELS[section.id]}`}
                checked={!section.hidden}
                disabled={!loaded}
                onCheckedChange={(checked) => setSections(sections.map((item) => (item.id === section.id ? { ...item, hidden: !checked } : item)))}
              />
              <span className="flex-1 truncate text-[0.8125rem]">{HOME_SECTION_LABELS[section.id]}</span>
              <Button variant="ghost" size="icon-sm" aria-label={`Move ${HOME_SECTION_LABELS[section.id]} up`} disabled={!loaded || index === 0} onClick={() => setSections(moveSection(sections, section.id, -1, listed))}>
                <ArrowUp />
              </Button>
              <Button variant="ghost" size="icon-sm" aria-label={`Move ${HOME_SECTION_LABELS[section.id]} down`} disabled={!loaded || index === rows.length - 1} onClick={() => setSections(moveSection(sections, section.id, 1, listed))}>
                <ArrowDown />
              </Button>
            </li>
          ))}
        </ul>
        <DialogFooter showCloseButton>
          <Button variant="ghost" disabled={!loaded} onClick={() => { onDeviceStartChange(null); onChange(DEFAULT_HOME_LAYOUT) }}>
            Reset to default
          </Button>
        </DialogFooter>
      </DialogContent>
    </Dialog>
  )
}
