import { axisLabel, chartLabel, chartPoints, chartTable, compactNumber, type ChartSpec, donutSlices, niceTicks, wholeValues } from '@orbit/assistant'
import { useState } from 'react'
import { Pressable, ScrollView, View } from 'react-native'
import Svg, { Circle, G, Line, Path, Rect } from 'react-native-svg'

import { arcPath, barPath, labelIndexes, linePath } from '../../data/chart-geometry'
import { type Colors, useTheme } from '../../theme'
import { Text } from '../../ui'

const PLOT = 160
const GUTTER = 32
const X_LABELS = 18

// Series take the theme's categorical hues in a fixed order (the web's --chart-1…6), so a series keeps its color
// whatever else the view shows. "Other" is gray: it is a bucket, not an entity.
const hue = (colors: Colors, i: number) => colors[`chart${(i % 6) + 1}` as keyof Colors]

function Legend({ items }: { items: { label: string; color: string; value?: number }[] }) {
  return (
    <View accessibilityLabel="Legend" className="flex-row flex-wrap gap-x-3 gap-y-1">
      {items.map((item, i) => (
        <View key={i} className="min-w-0 flex-row items-center gap-1.5">
          <View className="size-2 rounded-[2px]" style={{ backgroundColor: item.color }} />
          <Text numberOfLines={1} className="text-[12px] text-muted-foreground">{item.label}</Text>
          {item.value !== undefined ? <Text className="text-[12px]">{item.value.toLocaleString()}</Text> : null}
        </View>
      ))}
    </View>
  )
}

function ChartTable({ spec }: { spec: ChartSpec }) {
  const { columns, rows } = chartTable(spec)
  return (
    <ScrollView horizontal>
      <View>
        <View className="flex-row">
          {columns.map((c, i) => <Text key={i} numberOfLines={1} className={`w-24 py-1 pr-3 font-noto-medium text-[12px] text-muted-foreground ${i ? 'text-right' : ''}`}>{c.label}</Text>)}
        </View>
        {rows.map((row, r) => (
          <View key={r} className="flex-row border-t border-border">
            {row.map((cell, i) => <Text key={i} className={`w-24 py-1 pr-3 text-[12px] ${i ? 'text-right' : ''}`}>{cell}</Text>)}
          </View>
        ))}
      </View>
    </ScrollView>
  )
}

function Cartesian({ spec, width }: { spec: ChartSpec; width: number }) {
  const { colors } = useTheme()
  const [selected, setSelected] = useState<number | null>(null)
  const points = chartPoints(spec)
  const values = points.flatMap((p) => p.values)
  const ticks = niceTicks(Math.min(...values), Math.max(...values), 4, wholeValues(spec))
  const [lo, hi] = [ticks[0], ticks[ticks.length - 1]]
  const plotWidth = Math.max(1, width - GUTTER)
  const y = (v: number) => 4 + (PLOT - 4) * (1 - (v - lo) / (hi - lo))
  const band = plotWidth / points.length
  const centre = (i: number) => GUTTER + band * (i + 0.5)
  const bars = spec.series.length
  const barWidth = Math.min(28, Math.max(2, (band * 0.7 - (bars - 1) * 2) / bars))
  const groupWidth = barWidth * bars + (bars - 1) * 2
  // Few points get markers; many would crowd the line.
  const dots = points.length <= 12
  const readout = selected === null ? null : points[selected]
  return (
    <View className="gap-1.5">
      <View style={{ height: PLOT + X_LABELS }}>
        <Svg width={width} height={PLOT}>
          {ticks.map((t) => <Line key={t} x1={GUTTER} x2={width} y1={y(t)} y2={y(t)} stroke={colors.border} strokeWidth={t === 0 ? 1 : 0.5} />)}
          {spec.kind === 'bar'
            ? points.flatMap((p, i) =>
                p.values.map((v, s) => (
                  <Path key={`${i}-${s}`} d={barPath(centre(i) - groupWidth / 2 + s * (barWidth + 2), y(0), y(v), barWidth, 4)} fill={hue(colors, s)} opacity={selected === null || selected === i ? 1 : 0.45} />
                )),
              )
            : spec.series.map((_, s) => {
                const line = points.map((p, i) => [centre(i), y(p.values[s])] as [number, number])
                return (
                  <G key={s}>
                    {spec.kind === 'area' ? <Path d={`${linePath(line)} L${line[line.length - 1][0]} ${y(Math.max(lo, 0))} L${line[0][0]} ${y(Math.max(lo, 0))} Z`} fill={hue(colors, s)} fillOpacity={0.12} /> : null}
                    <Path d={linePath(line)} stroke={hue(colors, s)} strokeWidth={2} fill="none" strokeLinejoin="round" strokeLinecap="round" />
                    {line.map(([cx, cy], i) => (dots || selected === i ? <Circle key={i} cx={cx} cy={cy} r={selected === i ? 4 : 3} fill={colors.card} stroke={hue(colors, s)} strokeWidth={2} /> : null))}
                  </G>
                )
              })}
          {selected !== null && spec.kind !== 'bar' ? <Line x1={centre(selected)} x2={centre(selected)} y1={4} y2={PLOT} stroke={colors.border} strokeWidth={1} /> : null}
          {/* each column is a target as wide as its band, larger than the marks in it */}
          {points.map((p, i) => (
            <Rect key={i} x={GUTTER + band * i} y={0} width={band} height={PLOT} fill="transparent" onPress={() => setSelected((s) => (s === i ? null : i))} accessibilityLabel={p.x} />
          ))}
        </Svg>
        {ticks.map((t) => (
          <Text key={t} numberOfLines={1} className="absolute left-0 w-7 text-right text-[11px] text-muted-foreground" style={{ top: y(t) - 8 }}>
            {compactNumber(t)}
          </Text>
        ))}
        {labelIndexes(points.length, Math.max(2, Math.floor(plotWidth / 64))).map((i) => (
          <Text key={i} numberOfLines={1} className="absolute w-16 text-center text-[11px] text-muted-foreground" style={{ top: PLOT + 2, left: centre(i) - 32 }}>
            {axisLabel(points[i].x)}
          </Text>
        ))}
      </View>
      {readout ? (
        <Text className="text-[12px]">
          <Text className="font-noto-medium text-[12px]">{`${readout.x}: `}</Text>
          {spec.series.map((s, i) => `${s.label} ${readout.values[i].toLocaleString()}`).join(', ')}
        </Text>
      ) : null}
    </View>
  )
}

function Donut({ slices, width }: { slices: ReturnType<typeof donutSlices>; width: number }) {
  const { colors } = useTheme()
  const size = Math.min(width, 152)
  const total = slices.reduce((sum, s) => sum + s.value, 0)
  let angle = 0
  return (
    <View className="items-center">
      <Svg width={size} height={size}>
        {slices.map((s, i) => {
          const start = angle
          angle += (s.value / total) * Math.PI * 2
          // a 2px ring of the card between slices keeps neighbors apart
          return <Path key={i} d={arcPath(size / 2, size / 2, size * 0.27, size / 2 - 1, start, angle)} fill={s.other ? colors.mutedForeground : hue(colors, i)} stroke={colors.card} strokeWidth={slices.length > 1 ? 2 : 0} />
        })}
      </Svg>
    </View>
  )
}

/** The catalog's Chart: bar, line, area or donut over the theme's chart hues, with a table view of the same rows. */
export function AssistantChart({ spec }: { spec: ChartSpec }) {
  const { colors } = useTheme()
  const [table, setTable] = useState(false)
  const [width, setWidth] = useState(0)
  const slices = spec.kind === 'donut' ? donutSlices(spec) : []
  // A donut names every slice with its value; other charts need a legend only for two series or more.
  const legend =
    spec.kind === 'donut'
      ? slices.map((s, i) => ({ label: s.label, color: s.other ? colors.mutedForeground : hue(colors, i), value: s.value }))
      : spec.series.length > 1
        ? spec.series.map((s, i) => ({ label: s.label, color: hue(colors, i) }))
        : null
  return (
    <View className="min-w-0 gap-2" onLayout={(e) => setWidth(e.nativeEvent.layout.width)}>
      <View className="min-h-6 flex-row items-center justify-between gap-2">
        {spec.title ? <Text numberOfLines={1} className="min-w-0 flex-1 font-noto-medium text-[12px]">{spec.title}</Text> : <View />}
        <Pressable accessibilityRole="button" hitSlop={8} onPress={() => setTable((t) => !t)} className="active:opacity-60">
          <Text className="text-[12px] text-muted-foreground">{table ? 'Show chart' : 'Show table'}</Text>
        </Pressable>
      </View>
      {table ? (
        <ChartTable spec={spec} />
      ) : (
        <>
          {legend && spec.kind !== 'donut' ? <Legend items={legend} /> : null}
          {width > 0 ? (
            <View accessible accessibilityRole="image" accessibilityLabel={chartLabel(spec)}>
              {spec.kind === 'donut' ? (
                slices.length ? <Donut slices={slices} width={width} /> : <Text className="text-[12px] text-muted-foreground">Nothing to chart.</Text>
              ) : (
                <Cartesian spec={spec} width={width} />
              )}
            </View>
          ) : null}
          {legend && spec.kind === 'donut' ? <Legend items={legend} /> : null}
        </>
      )}
    </View>
  )
}
