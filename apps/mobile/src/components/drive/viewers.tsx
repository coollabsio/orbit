import { useEvent } from 'expo'
import { useAudioPlayer, useAudioPlayerStatus } from 'expo-audio'
import { useVideoPlayer, VideoView } from 'expo-video'
import { type ComponentType, type ReactElement, type Ref, useEffect, useRef, useState } from 'react'
import { FlatList, Image, ScrollView, View } from 'react-native'
import { WebView as NativeWebView } from 'react-native-webview'

import type { DriveItem } from '@orbit/api/generated/types.gen'

import { downloadPath, formatBytes, TEXT_PREVIEW_MAX } from '../../drive/driveLib'
import { allowPdfEmbedRequest, pdfEmbedMessage, pdfEmbedUri, pdfEmbedWhitelist } from '../../drive/pdfEmbed'
import { cutPreview, isTruncated, previewStatus, previewTotal, TEXT_PREVIEW_RANGE } from '../../drive/textPreview'
import { useOrbit } from '../../orbit-context'
import { errorMessage } from '../../session-context'
import { alpha, useTheme } from '../../theme'
import { Button, IconButton, Spinner, Text } from '../../ui'
import { openFile } from '../tasks/files'

/** What a viewer needs: the API url of the file's bytes, and the bearer headers for it (never put in a URL). */
function useSource(item: DriveItem) {
  const { session, workspaceId } = useOrbit()
  // `token` is for `openFile` and the fetch only; the players and the Image get `media` (uri and headers, nothing else)
  const uri = `${session.server}${downloadPath(workspaceId, item)}`
  const headers = { Authorization: `Bearer ${session.token}` }
  return { token: session.token, uri, headers, media: { uri, headers } }
}

/** Download the file with the session and hand it to the system preview (where it can be saved or shared). */
export function useDownload(item: DriveItem) {
  const source = useSource(item)
  const [busy, setBusy] = useState(false)
  const [error, setError] = useState<string | null>(null)
  const run = async () => {
    if (busy) return
    setBusy(true)
    setError(null)
    try {
      await openFile(source.uri, item.name, source.token)
    } catch (reason) {
      setError(errorMessage(reason))
    } finally {
      setBusy(false)
    }
  }
  return { run, busy, error }
}

/** A file without a preview, or one whose preview failed: what it is, and Download. */
export function NoPreview({ item, reason }: { item: DriveItem; reason?: string }) {
  const download = useDownload(item)
  return (
    <View className="flex-1 items-center justify-center gap-3 p-6">
      <Text className="text-center text-[14px] leading-[22px] text-muted-foreground">{reason ?? 'There is no preview for this file. Open its details or download it.'}</Text>
      <Text className="text-center text-[12px] text-muted-foreground">
        {item.media_type ?? 'File'} · {formatBytes(item.byte_size)}
      </Text>
      <Button label="Download" icon="download" variant="outline" loading={download.busy} onPress={() => void download.run()} />
      {download.error ? <Text className="text-center text-[12px] text-destructive">{download.error}</Text> : null}
    </View>
  )
}

/** An image with pinch zoom (iOS scroll-view zoom; Android shows it fitted). */
export function ImageBody({ item }: { item: DriveItem }) {
  const source = useSource(item)
  const [failed, setFailed] = useState(false)
  const [loading, setLoading] = useState(true)
  // The scroll view's size, measured: a percentage height inside a scroll view's content can resolve to 0.
  const [box, setBox] = useState<{ width: number; height: number } | null>(null)
  const { width, height } = box ?? { width: 0, height: 0 }
  if (failed) return <NoPreview item={item} reason="This image cannot be shown. Download it to open it." />
  return (
    <View className="flex-1 bg-black" onLayout={(event) => setBox({ width: event.nativeEvent.layout.width, height: event.nativeEvent.layout.height })}>
      <ScrollView
        className="flex-1"
        contentContainerStyle={{ width, height }}
        maximumZoomScale={5}
        minimumZoomScale={1}
        bouncesZoom
        centerContent
        showsHorizontalScrollIndicator={false}
        showsVerticalScrollIndicator={false}
      >
        <Image
          accessibilityLabel={item.name}
          accessibilityIgnoresInvertColors
          source={source.media}
          resizeMode="contain"
          style={{ width, height }}
          onLoadEnd={() => setLoading(false)}
          onError={() => setFailed(true)}
        />
      </ScrollView>
      {loading ? (
        <View pointerEvents="none" className="absolute inset-0 items-center justify-center">
          <Spinner />
        </View>
      ) : null}
    </View>
  )
}

export function VideoBody({ item }: { item: DriveItem }) {
  const source = useSource(item)
  const player = useVideoPlayer(source.media, (instance) => {
    instance.loop = false
  })
  const { status } = useEvent(player, 'statusChange', { status: player.status })
  if (status === 'error') return <NoPreview item={item} reason="This video cannot be played. Download it to open it." />
  return (
    <View className="flex-1 bg-black">
      <VideoView player={player} nativeControls contentFit="contain" style={{ flex: 1 }} />
      {status === 'loading' ? (
        <View pointerEvents="none" className="absolute inset-0 items-center justify-center">
          <Spinner />
        </View>
      ) : null}
    </View>
  )
}

const clock = (seconds: number) => {
  const total = Math.max(0, Math.floor(Number.isFinite(seconds) ? seconds : 0))
  return `${Math.floor(total / 60)}:${String(total % 60).padStart(2, '0')}`
}

export function AudioBody({ item }: { item: DriveItem }) {
  const { colors } = useTheme()
  const source = useSource(item)
  const player = useAudioPlayer(source.media)
  const status = useAudioPlayerStatus(player)
  const [slow, setSlow] = useState(false)
  // expo-audio has no error signal on the player status: a file still not loaded after a minute cannot be played.
  useEffect(() => {
    if (status.isLoaded) return
    const timer = setTimeout(() => setSlow(true), 60_000)
    return () => clearTimeout(timer)
  }, [status.isLoaded])
  if (slow && !status.isLoaded) return <NoPreview item={item} reason="This audio cannot be played. Download it to open it." />
  const progress = status.duration > 0 ? Math.min(1, status.currentTime / status.duration) : 0
  return (
    <View className="flex-1 items-center justify-center gap-5 p-6">
      <View className="h-1 w-full max-w-[420px] overflow-hidden rounded-full bg-muted">
        <View className="h-1 bg-primary" style={{ width: `${progress * 100}%` }} />
      </View>
      <Text className="text-[12px] text-muted-foreground">
        {clock(status.currentTime)} / {clock(status.duration)}
      </Text>
      <View className="flex-row items-center gap-4">
        <IconButton icon="back" label="Back 15 seconds" size={44} iconSize={22} color={alpha(colors.foreground, 0.8)} disabled={!status.isLoaded} onPress={() => void player.seekTo(Math.max(0, status.currentTime - 15))} />
        {status.isLoaded ? (
          <IconButton
            icon={status.playing ? 'pauseCircle' : 'play'}
            label={status.playing ? 'Pause' : 'Play'}
            variant="primary"
            size={56}
            iconSize={26}
            color={colors.primaryForeground}
            onPress={() => (status.playing ? player.pause() : player.play())}
          />
        ) : (
          <View className="size-14 items-center justify-center">
            <Spinner />
          </View>
        )}
        <IconButton icon="forward" label="Forward 15 seconds" size={44} iconSize={22} color={alpha(colors.foreground, 0.8)} disabled={!status.isLoaded} onPress={() => void player.seekTo(Math.min(status.duration, status.currentTime + 15))} />
      </View>
    </View>
  )
}

/**
 * The props of `react-native-webview` that the PDF host sets. The package's own types (an intersection of the iOS,
 * Android and Windows props) do not resolve in this project's TypeScript, so the component is typed by what is used.
 */
interface PdfWebViewHandle {
  postMessage: (data: string) => void
}
interface PdfWebViewProps {
  ref?: Ref<PdfWebViewHandle>
  source: { uri: string }
  originWhitelist: string[]
  onShouldStartLoadWithRequest: (request: { url: string }) => boolean
  javaScriptEnabled: boolean
  domStorageEnabled: boolean
  allowFileAccess: boolean
  setSupportMultipleWindows: boolean
  javaScriptCanOpenWindowsAutomatically: boolean
  cacheEnabled: boolean
  incognito: boolean
  onLoadEnd: (event: { nativeEvent: { url: string } }) => void
  onNavigationStateChange: (state: { url: string }) => void
  onError: () => void
  onHttpError: () => void
  startInLoadingState: boolean
  renderLoading: () => ReactElement
  style: { flex: number }
}
const WebView = NativeWebView as unknown as ComponentType<PdfWebViewProps>

/** The page loads, then the app sends it ONE message: the download path and the token (see `pdfEmbed.ts`). */
const PDF_RESEND_MS = 600

export function PdfBody({ item }: { item: DriveItem }) {
  const { session, workspaceId } = useOrbit()
  const webView = useRef<PdfWebViewHandle>(null)
  const [failed, setFailed] = useState(false)
  const timer = useRef<ReturnType<typeof setTimeout> | undefined>(undefined)
  const current = useRef('')
  useEffect(() => () => clearTimeout(timer.current), [])
  // The token goes only to the embed page: never post while another page (or none) is showing.
  const send = () => {
    if (allowPdfEmbedRequest(current.current, session.server)) webView.current?.postMessage(pdfEmbedMessage(workspaceId, item.id, session.token))
  }
  if (failed) return <NoPreview item={item} reason="This PDF cannot be shown here. Download it to open it." />
  return (
    <WebView
      ref={webView}
      source={{ uri: pdfEmbedUri(session.server) }}
      originWhitelist={pdfEmbedWhitelist(session.server)}
      onShouldStartLoadWithRequest={(request) => allowPdfEmbedRequest(request.url, session.server)}
      javaScriptEnabled
      domStorageEnabled={false}
      allowFileAccess={false}
      setSupportMultipleWindows={false}
      javaScriptCanOpenWindowsAutomatically={false}
      cacheEnabled={false}
      incognito
      onNavigationStateChange={(state) => {
        current.current = state.url
      }}
      onLoadEnd={(event) => {
        current.current = event.nativeEvent.url
        send()
        // The page has no "ready" signal and its listener can start just after the load event: say it again.
        clearTimeout(timer.current)
        timer.current = setTimeout(send, PDF_RESEND_MS)
      }}
      onError={() => setFailed(true)}
      onHttpError={() => setFailed(true)}
      startInLoadingState
      renderLoading={() => (
        <View className="absolute inset-0 items-center justify-center bg-background">
          <Spinner />
        </View>
      )}
      style={{ flex: 1 }}
    />
  )
}

type Preview = { lines: string[]; truncated: boolean }

/** The first 2 MB of a text file, fetched with `Range`: 200 and 206 carry it, 416 is an empty file. */
export function TextBody({ item }: { item: DriveItem }) {
  const source = useSource(item)
  const [state, setState] = useState<Preview | 'failed' | null>(null)
  useEffect(() => {
    const controller = new AbortController()
    let live = true
    void (async () => {
      try {
        const response = await fetch(source.uri, { headers: { ...source.headers, Range: TEXT_PREVIEW_RANGE }, signal: controller.signal })
        const kind = previewStatus(response.status)
        if (kind === 'empty') return live ? setState({ lines: [], truncated: false }) : undefined
        if (kind === 'failed') throw new Error(`HTTP ${response.status}`)
        // A server that ignores `Range` would send the whole file: stop before the body is read.
        const length = Number(response.headers.get('content-length') ?? 0)
        if (response.status === 200 && length > TEXT_PREVIEW_MAX) {
          controller.abort()
          throw new Error('too large')
        }
        const total = previewTotal(response.headers.get('content-range'), item.byte_size)
        const truncated = isTruncated(total)
        const text = cutPreview(await response.text(), truncated)
        if (live) setState({ lines: text === '' ? [] : text.split('\n'), truncated })
      } catch {
        if (live) setState('failed')
      }
    })()
    return () => {
      live = false
      controller.abort()
    }
  }, [source.uri, source.token, item.byte_size])
  if (state === null) {
    return (
      <View className="flex-1 items-center justify-center">
        <Spinner />
      </View>
    )
  }
  if (state === 'failed') return <NoPreview item={item} reason="The preview could not be loaded. Download the file to open it." />
  if (state.lines.length === 0 && !state.truncated) {
    return (
      <View className="p-4">
        <Text className="text-[14px] text-muted-foreground">This file is empty.</Text>
      </View>
    )
  }
  // One Text per line in a virtualized list: a single 2 MB Text is slow to lay out.
  return (
    <FlatList
      className="flex-1"
      contentContainerClassName="p-4"
      data={state.lines}
      keyExtractor={(_, index) => String(index)}
      initialNumToRender={60}
      windowSize={11}
      renderItem={({ item: line }) => (
        <Text selectable className="font-mono text-[12px] leading-[18px] text-foreground/90">
          {line === '' ? ' ' : line}
        </Text>
      )}
      ListFooterComponent={state.truncated ? <Text className="mt-3 text-[12px] text-muted-foreground">Preview shows the first {formatBytes(TEXT_PREVIEW_MAX)}. Download the file to see all of it.</Text> : undefined}
    />
  )
}
