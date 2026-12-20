import { useState } from 'react'
import { Area, AreaChart, Bar, BarChart, CartesianGrid, Cell, Line, LineChart, Pie, PieChart, XAxis, YAxis } from 'recharts'
import { axisLabel, chartLabel, chartPoints, chartTable, compactNumber, donutSlices, niceTicks, wholeValues, type ChartSpec } from '@orbit/assistant'
import { Button } from '@/components/ui/button'
import { ChartContainer, ChartTooltip, ChartTooltipContent, type ChartConfig } from '@/components/ui/chart'

// Series take the theme's categorical hues in a fixed order (index.css, --chart-1…6), so a series keeps its color
// whatever else the view shows. "Other" is gray: it is a bucket, not an entity.
const hue = (i: number) => `var(--chart-${i + 1})`
const otherHue = 'var(--muted-foreground)'
const key = (i: number) => `s${i}`

function Legend({ items }: { items: { label: string; color: string; value?: number }[] }) {
  return (
    <ul aria-label="Legend" className="flex flex-wrap gap-x-3 gap-y-1 text-xs">
      {items.map((item, i) => (
        <li key={i} className="flex min-w-0 items-center gap-1.5">
          <span aria-hidden className="size-2 shrink-0 rounded-[2px]" style={{ background: item.color }} />
          <span className="truncate text-muted-foreground">{item.label}</span>
          {item.value !== undefined ? <span className="tabular-nums text-foreground">{item.value.toLocaleString()}</span> : null}
        </li>
      ))}
    </ul>
  )
}

function ChartTable({ spec }: { spec: ChartSpec }) {
  const { columns, rows } = chartTable(spec)
  return (
    <div className="max-h-64 min-w-0 overflow-auto">
      <table className="w-full text-left text-xs">
        <thead className="text-muted-foreground">
          <tr>{columns.map((c, i) => <th key={i} className={i ? 'py-1 pl-3 text-right font-medium whitespace-nowrap' : 'py-1 font-medium whitespace-nowrap'}>{c.label}</th>)}</tr>
        </thead>
        <tbody className="divide-y divide-border">
          {rows.map((row, r) => <tr key={r}>{row.map((cell, i) => <td key={i} className={i ? 'py-1 pl-3 text-right tabular-nums' : 'py-1'}>{cell}</td>)}</tr>)}
        </tbody>
      </table>
    </div>
  )
}

function Cartesian({ spec }: { spec: ChartSpec }) {
  const data = chartPoints(spec).map((p) => Object.fromEntries([['x', p.x], ...p.values.map((v, i) => [key(i), v])]))
  // Labels only: a config color makes ChartContainer write a <style> element, which the CSP blocks; the marks take
  // their color directly.
  const config: ChartConfig = Object.fromEntries(spec.series.map((s, i) => [key(i), { label: s.label }]))
  // the same round steps as on mobile; counts step by whole numbers
  const values = chartPoints(spec).flatMap((p) => p.values)
  const ticks = niceTicks(Math.min(...values), Math.max(...values), 4, wholeValues(spec))
  const axes = (
    <>
      <CartesianGrid vertical={false} />
      <XAxis dataKey="x" tickLine={false} axisLine={false} tickMargin={6} minTickGap={6} interval="preserveStartEnd" tickFormatter={axisLabel} />
      <YAxis width={32} tickLine={false} axisLine={false} tickMargin={4} tickFormatter={compactNumber} ticks={ticks} domain={[ticks[0], ticks[ticks.length - 1]]} />
    </>
  )
  // Few points get markers; many would crowd the line.
  const dot = data.length <= 12 ? { r: 3, strokeWidth: 2, fill: 'var(--card)' } : false
  return (
    <ChartContainer config={config} className="aspect-auto h-44 w-full">
      {spec.kind === 'bar' ? (
        <BarChart data={data} barGap={2} margin={{ top: 4, right: 4, left: 0, bottom: 0 }}>
          {axes}
          <ChartTooltip cursor={false} content={<ChartTooltipContent indicator="dot" />} />
          {spec.series.map((_, i) => <Bar key={i} dataKey={key(i)} fill={hue(i)} radius={[4, 4, 0, 0]} maxBarSize={28} isAnimationActive={false} />)}
        </BarChart>
      ) : spec.kind === 'line' ? (
        <LineChart data={data} margin={{ top: 4, right: 8, left: 0, bottom: 0 }}>
          {axes}
          <ChartTooltip content={<ChartTooltipContent indicator="line" />} />
          {spec.series.map((_, i) => <Line key={i} dataKey={key(i)} type="linear" stroke={hue(i)} strokeWidth={2} dot={dot} activeDot={{ r: 4, fill: 'var(--card)', stroke: hue(i), strokeWidth: 2 }} isAnimationActive={false} />)}
        </LineChart>
      ) : (
        <AreaChart data={data} margin={{ top: 4, right: 8, left: 0, bottom: 0 }}>
          {axes}
          <ChartTooltip content={<ChartTooltipContent indicator="line" />} />
          {spec.series.map((_, i) => <Area key={i} dataKey={key(i)} type="linear" stroke={hue(i)} strokeWidth={2} fill={hue(i)} fillOpacity={0.12} isAnimationActive={false} />)}
        </AreaChart>
      )}
    </ChartContainer>
  )
}

function Donut({ slices }: { slices: ReturnType<typeof donutSlices> }) {
  const config: ChartConfig = Object.fromEntries(slices.map((s, i) => [key(i), { label: s.label }]))
  const data = slices.map((s, i) => ({ name: key(i), value: s.value, fill: s.other ? otherHue : hue(i) }))
  return (
    <ChartContainer config={config} className="aspect-auto h-40 w-full">
      <PieChart>
        <ChartTooltip content={<ChartTooltipContent nameKey="name" hideLabel />} />
        {/* a 2px ring of the card between slices keeps neighbors apart */}
        <Pie data={data} dataKey="value" nameKey="name" innerRadius="58%" outerRadius="92%" stroke="var(--card)" strokeWidth={2} isAnimationActive={false}>
          {data.map((d) => <Cell key={d.name} fill={d.fill} />)}
        </Pie>
      </PieChart>
    </ChartContainer>
  )
}

/** The catalog's Chart: bar, line, area or donut over the theme's chart hues, with a table view of the same rows. */
export function AssistantChart({ spec }: { spec: ChartSpec }) {
  const [table, setTable] = useState(false)
  const slices = spec.kind === 'donut' ? donutSlices(spec) : []
  // A donut names every slice with its value; other charts need a legend only for two series or more.
  const legend =
    spec.kind === 'donut'
      ? slices.map((s, i) => ({ label: s.label, color: s.other ? otherHue : hue(i), value: s.value }))
      : spec.series.length > 1
        ? spec.series.map((s, i) => ({ label: s.label, color: hue(i) }))
        : null
  return (
    <figure aria-label={chartLabel(spec)} className="m-0 flex min-w-0 flex-col gap-2">
      <div className="flex min-h-6 items-center justify-between gap-2">
        {spec.title ? <figcaption className="min-w-0 truncate text-xs font-medium">{spec.title}</figcaption> : <span />}
        <Button size="xs" variant="ghost" className="shrink-0 text-muted-foreground" onClick={() => setTable((t) => !t)}>
          {table ? 'Show chart' : 'Show table'}
        </Button>
      </div>
      {table ? (
        <ChartTable spec={spec} />
      ) : (
        <>
          {legend && spec.kind !== 'donut' ? <Legend items={legend} /> : null}
          {spec.kind === 'donut' ? (
            slices.length ? <Donut slices={slices} /> : <p className="text-xs text-muted-foreground">Nothing to chart.</p>
          ) : (
            <Cartesian spec={spec} />
          )}
          {legend && spec.kind === 'donut' ? <Legend items={legend} /> : null}
        </>
      )}
    </figure>
  )
}
