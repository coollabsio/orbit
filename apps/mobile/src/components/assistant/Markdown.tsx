import { type Href, router } from 'expo-router'
import { Fragment, memo, type ReactNode } from 'react'
import { Linking, ScrollView, View } from 'react-native'

import { linkRoute, parseMarkdown, type Block, type Inline } from '../../data/markdown-blocks'
import { useOrbit } from '../../orbit-context'
import { Text } from '../../ui'

/**
 * An answer of the assistant as the web shows it: headings, lists, quotes, code, tables and inline marks. A `view`
 * (the Markdown of a shown view) is smaller; a `note` of the work is smaller still, and muted.
 */
export const Markdown = memo(function Markdown({ text, variant = 'answer' }: { text: string; variant?: 'answer' | 'view' | 'note' }) {
  const small = variant !== 'answer'
  const { session } = useOrbit()
  const open = (href: string) => {
    const target = linkRoute(href, session.server)
    if (!target) return
    if ('route' in target) router.push(target.route as Href)
    else void Linking.openURL(target.url)
  }
  const tone = { answer: 'text-[15px] leading-[23px]', view: 'text-[13px] leading-[19px]', note: 'text-[12px] leading-[18px] text-muted-foreground' }[variant]
  return <View className={small ? 'min-w-0 gap-1' : 'min-w-0 gap-2.5'}>{renderBlocks(parseMarkdown(text), { tone, small, open }, 'b')}</View>
})

type Style = { tone: string; small: boolean; open: (href: string) => void }

function renderInline(nodes: Inline[], style: Style, key: string): ReactNode[] {
  return nodes.map((node, i) => {
    const k = `${key}.${i}`
    switch (node.type) {
      case 'text':
        return <Fragment key={k}>{node.text}</Fragment>
      case 'strong':
        return <Text key={k} className="font-noto-semibold">{renderInline(node.children, style, k)}</Text>
      case 'em':
        return <Text key={k} style={{ fontStyle: 'italic' }}>{renderInline(node.children, style, k)}</Text>
      case 'strike':
        return <Text key={k} className="line-through">{renderInline(node.children, style, k)}</Text>
      case 'code':
        return <Text key={k} className="bg-muted font-mono text-[0.9em]">{` ${node.text} `}</Text>
      case 'link':
        return (
          <Text key={k} accessibilityRole="link" onPress={() => style.open(node.href)} className="text-primary underline">
            {renderInline(node.children, style, k)}
          </Text>
        )
    }
  })
}

const headingSize = ['', 'text-[19px] leading-[26px]', 'text-[17px] leading-[24px]', 'text-[16px] leading-[23px]']

function renderBlocks(blocks: Block[], style: Style, key: string): ReactNode[] {
  return blocks.map((block, i) => {
    const k = `${key}.${i}`
    switch (block.type) {
      case 'paragraph':
        return <Text key={k} selectable className={style.tone}>{renderInline(block.inline, style, k)}</Text>
      case 'heading':
        return (
          <Text key={k} selectable accessibilityRole="header" className={`font-noto-semibold ${style.small ? style.tone : (headingSize[block.level] ?? style.tone)}`}>
            {renderInline(block.inline, style, k)}
          </Text>
        )
      case 'rule':
        return <View key={k} className="my-1 h-px bg-border" />
      case 'quote':
        return (
          <View key={k} className="min-w-0 gap-2 border-l-2 border-border pl-3 opacity-80">
            {renderBlocks(block.blocks, style, k)}
          </View>
        )
      case 'code':
        return (
          <ScrollView key={k} horizontal showsHorizontalScrollIndicator={false} className="rounded-lg bg-muted" contentContainerClassName="p-3">
            <Text selectable className="font-mono text-[13px] leading-[19px]">{block.text}</Text>
          </ScrollView>
        )
      case 'list':
        return (
          <View key={k} className="min-w-0 gap-1">
            {block.items.map((item, n) => (
              <View key={`${k}.${n}`} className="min-w-0 flex-row gap-2">
                <Text className={`${style.tone} min-w-4 text-muted-foreground`}>
                  {item.checked !== null ? (item.checked ? '☑' : '☐') : block.ordered ? `${block.start + n}.` : '•'}
                </Text>
                <View className="min-w-0 flex-1 gap-1">
                  <Text selectable className={style.tone}>{renderInline(item.inline, style, `${k}.${n}`)}</Text>
                  {item.children.length ? renderBlocks(item.children, style, `${k}.${n}c`) : null}
                </View>
              </View>
            ))}
          </View>
        )
      case 'table':
        return (
          <ScrollView key={k} horizontal showsHorizontalScrollIndicator={false} className="rounded-lg border border-border">
            <View>
              {[block.header, ...block.rows].map((row, r) => (
                <View key={`${k}.${r}`} className={`flex-row ${r ? 'border-t border-border' : 'bg-muted'}`}>
                  {row.map((cell, c) => (
                    <Text key={c} selectable className={`w-36 px-2.5 py-1.5 text-[13px] leading-[19px] ${r ? '' : 'font-noto-semibold'}`}>
                      {renderInline(cell, style, `${k}.${r}.${c}`)}
                    </Text>
                  ))}
                </View>
              ))}
            </View>
          </ScrollView>
        )
    }
  })
}
