import { mcpClientCommands, mcpUrl } from '@orbit/api/mcp'
import * as Clipboard from 'expo-clipboard'
import { Link } from 'expo-router'
import { type ReactNode, useEffect, useState } from 'react'
import { View } from 'react-native'

import { Note, RowIcon, RowText, SettingsCard, SettingsRow, SettingsShell, type SettingsNavItem, SmallOutlineButton } from './Shell'
import { useDisconnectOAuth, useOAuthConnections } from '../../hooks/account'
import { useOrbit } from '../../orbit-context'
import { errorMessage } from '../../session-context'
import { Button, Text } from '../../ui'

/**
 * The account's Agentic page: the MCP server address, the command that adds it to each client, and the connected
 * clients. The workspace shows the same cards on its API & MCP page (`settings/api.tsx`).
 */
export function AgenticScreen({ title, nav }: { title: string; nav: readonly SettingsNavItem[] }) {
  const connections = useOAuthConnections()
  return (
    <SettingsShell title={title} nav={nav} onRefresh={() => connections.refetch()}>
      <McpCards
        tokens={
          <>
            A client that cannot sign in with OAuth can send an API token with selected permissions instead. Create it in{' '}
            <Link href="/settings/tokens" className="text-foreground underline">
              Settings → Integrations → Tokens
            </Link>
            .
          </>
        }
      />
      <ConnectedApps />
    </SettingsShell>
  )
}

/** The MCP server address and the command that adds it to each client, each with the web's Copy button; `tokens` is the last note. */
export function McpCards({ tokens }: { tokens: ReactNode }) {
  const { session } = useOrbit()
  const url = mcpUrl(session.server)
  return (
    <>
      <SettingsCard title="MCP server" description="AI clients such as Claude, Codex and Grok can use tasks, docs, chat and mail through this address. Sign in with your Orbit account and select the workspace, projects and permissions.">
        <Code text={url} />
      </SettingsCard>

      <SettingsCard title="Connect a client" description="Run the command for your client in a terminal. Then sign in to Orbit in the browser, select the projects and permissions, then allow access.">
        <View className="gap-4">
          {mcpClientCommands(url).map((entry) => (
            <View key={entry.client} className="gap-1.5">
              <Text className="text-[13px] font-medium">{entry.client}</Text>
              <Code text={entry.command} />
              <Text className="text-xs text-muted-foreground">{entry.signIn}</Text>
            </View>
          ))}
          <Text className="text-xs text-muted-foreground">For a remote server, run claude mcp login orbit --no-browser or codex mcp login orbit --no-browser. Open the printed link in your browser, select “Client runs on a remote server”, then copy the callback URL into your terminal.</Text>
          <Text className="text-xs text-muted-foreground">{tokens}</Text>
        </View>
      </SettingsCard>
    </>
  )
}

/** The MCP clients with approved access, each with Disconnect. */
export function ConnectedApps() {
  const connections = useOAuthConnections()
  const disconnect = useDisconnectOAuth()
  const list = connections.data ?? []
  return (
    <SettingsCard title="Connected apps" description="MCP clients with approved Orbit access. Disconnecting an app stops its access and refresh tokens." flush>
      {connections.isPending ? <View className="p-4"><Note loading>Loading connections…</Note></View> : null}
      {connections.isError ? <View className="p-4"><Note error>Connections could not be loaded.</Note></View> : null}
      {connections.data && list.length === 0 ? <View className="p-4"><Note>No connected apps.</Note></View> : null}
      {list.map((connection, index) => (
        <SettingsRow key={connection.id} first={index === 0}>
          <RowIcon icon="robot" />
          <RowText title={connection.client_name} subtitle={`${connection.workspace_name} · ${connection.scope} · ${connection.project_names.join(', ')} · Connected ${connectedAt(connection.created_at)}`} />
          <Button label="Disconnect" variant="ghost" size="sm" disabled={disconnect.isPending} onPress={() => disconnect.mutate(connection.id)} />
        </SettingsRow>
      ))}
      {disconnect.isError ? <View className="p-4"><Note error>The app could not be disconnected. {errorMessage(disconnect.error)}</Note></View> : null}
    </SettingsCard>
  )
}

const connectedAt = (millis: number) => new Date(millis).toLocaleString(undefined, { dateStyle: 'medium', timeStyle: 'short' })

/** The web's `CodeBlock`: the text on the faint muted fill, room on the right for the Copy button in the corner. */
function Code({ text }: { text: string }) {
  const [state, setState] = useState<'idle' | 'copied' | 'failed'>('idle')
  useEffect(() => {
    if (state === 'idle') return
    const timer = setTimeout(() => setState('idle'), 1600)
    return () => clearTimeout(timer)
  }, [state])
  const copy = () => Clipboard.setStringAsync(text).then((done) => setState(done ? 'copied' : 'failed'), () => setState('failed'))
  return (
    <View className="rounded-md bg-muted/50 py-2.5 pr-20 pl-3">
      <Text selectable className="font-mono text-xs leading-5 text-foreground">{text}</Text>
      <View className="absolute top-1.5 right-1.5">
        <SmallOutlineButton label={state === 'copied' ? 'Copied' : state === 'failed' ? 'Failed' : 'Copy'} accessibilityLabel="Copy code" icon="copy" muted state={state} onPress={() => void copy()} />
      </View>
    </View>
  )
}
