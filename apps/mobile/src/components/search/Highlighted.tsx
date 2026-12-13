import { leadToFirstMatch, splitByRanges } from '../../data/chat'
import { Text } from '../../ui'

/** One line with the matched words in semibold (Uniwind does not merge classes: a match gets its own set). */
export function Highlighted({ text, marks, className, matchClassName }: { text: string; marks: readonly (readonly [number, number])[] | undefined; className: string; matchClassName: string }) {
  return (
    <Text numberOfLines={1} className={className}>
      {leadToFirstMatch(splitByRanges(text, (marks ?? []).map(([start, end]) => [start, end])), 40).map((segment, index) =>
        segment.match ? <Text key={index} className={matchClassName}>{segment.text}</Text> : segment.text,
      )}
    </Text>
  )
}
