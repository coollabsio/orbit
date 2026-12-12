/**
 * A gallery view at phone size (spec P3 16.1): cards in 2 columns (1 for large cards), each with its preview (the row
 * page's cover, its body's first image or text, or a files property's first image), the title and the card properties.
 * The cards load a page at a time, the next one near the end.
 */
import { cardFace, galleryOf, type CardFace } from '@orbit/database/gallery'
import { PAGE_ROWS, rowWindow, windowRows, type Pin } from '@orbit/database/pages'
import type { Database, Row, ViewConfig, ViewContext } from '@orbit/database/types'
import { filledProperties } from '@orbit/database/values'
import { proxiedImageUrl } from '@orbit/editor/outsideUrl'
import { router } from 'expo-router'
import type { ReactElement } from 'react'
import { FlatList, Image, Pressable, View } from 'react-native'

import { withPageRelations, type ViewRequest } from '../../data/database-rows'
import { useServerImage } from '../../hooks/chat'
import { loadNext, useRowPages } from '../../hooks/database'
import { useOrbit } from '../../orbit-context'
import { Text } from '../../ui'
import { CellValue, PageLoader, RowTitle } from './cells'

export function Gallery({ databaseId, database, config, request, pins, created, ctx: viewCtx, header, empty, refresh }: {
  databaseId: string
  database: Database
  config: ViewConfig
  request: ViewRequest
  /** Rows added in this view: they stay first until the view changes. */
  pins: readonly Pin[]
  created: readonly Row[]
  ctx: ViewContext
  header: ReactElement
  empty: ReactElement
  refresh: ReactElement
}) {
  const { workspaceId } = useOrbit()
  const pages = useRowPages(databaseId, { ...request, limit: PAGE_ROWS }, database.properties)
  const rows = windowRows(rowWindow(pages.data, pages.rows, pins, created, PAGE_ROWS))
  const ctx = withPageRelations(viewCtx, pages.data)
  const gallery = galleryOf(config)
  const columns = gallery.size === 'large' ? 1 : 2
  const cardProperties = config.card_properties.flatMap((id) => database.properties.find((property) => property.id === id) ?? [])
  return (
    <FlatList
      key={columns}
      data={rows}
      numColumns={columns}
      keyExtractor={(row) => row.id}
      ListHeaderComponent={header}
      ListEmptyComponent={pages.query.isPending ? <PageLoader /> : empty}
      ListFooterComponent={pages.query.isFetchingNextPage ? <PageLoader /> : undefined}
      onEndReached={() => loadNext(pages.query)}
      onEndReachedThreshold={0.5}
      keyboardShouldPersistTaps="handled"
      contentContainerClassName="pb-8"
      columnWrapperClassName={columns > 1 ? 'justify-between px-3' : undefined}
      refreshControl={refresh}
      renderItem={({ item }) => {
        const face = cardFace(item, gallery, database.properties, workspaceId)
        return (
        <View className={columns > 1 ? 'w-[48.5%] mt-2.5' : 'mx-3 mt-2.5'}>
          <Pressable
            accessibilityRole="link"
            accessibilityLabel={item.title || 'Untitled'}
            onPress={() => router.push(`/docs/${item.id}`)}
            className="overflow-hidden rounded-md border border-border bg-card active:bg-muted"
          >
            {face ? <Preview face={face} fitImage={gallery.fitImage} /> : null}
            <View className="gap-1.5 px-2.5 py-2">
              <RowTitle row={item} />
              {filledProperties(item, cardProperties).map((property) => (
                <CellValue key={property.id} property={property} row={item} ctx={ctx} chip />
              ))}
            </View>
          </Pressable>
        </View>
        )
      }}
    />
  )
}

function Preview({ face, fitImage }: { face: CardFace; fitImage: boolean }) {
  const { session } = useOrbit()
  const image = useServerImage()
  return (
    <View className="aspect-[3/2] w-full overflow-hidden border-b border-border bg-muted">
      {face.kind === 'image' ? (
        <Image
          // an image on another server loads through Orbit, which hides the reader from it
          source={image(proxiedImageUrl(face.url, new URL(session.server).origin))}
          resizeMode={fitImage ? 'contain' : 'cover'}
          className="size-full"
          accessibilityIgnoresInvertColors
        />
      ) : face.kind === 'text' ? (
        <Text numberOfLines={5} className="px-2.5 pt-2 text-[12px] text-muted-foreground">
          {face.text}
        </Text>
      ) : null}
    </View>
  )
}
