import type { ReactNode } from 'react'
import { Link } from 'react-router'
import { mcpClientCommands, mcpUrl } from '@orbit/api/mcp'
import { SettingsCard } from '@/components/common/SettingsCard'
import { CopyCodeButton } from '@/components/common/CopyCodeButton'
import { OAuthConnections } from '@/features/auth/components/OAuthConnections'
import { linkOrigin } from '@/lib/orbitApp'

/** Account view: connect AI clients to Orbit's scoped MCP server, and see the connected ones. */
export function AgenticPage() {
  return (
    <>
      <McpServerCards tokens={<>
        A client that cannot sign in with OAuth can send an API token with selected permissions instead. Create it in{' '}
        <Link to="/settings/api" className="text-foreground underline underline-offset-2">Settings → API & MCP</Link>.
      </>} />
      <OAuthConnections />
    </>
  )
}

/** The MCP address and the setup command of each client. `tokens` says where API tokens are made. */
export function McpServerCards({ tokens }: { tokens: ReactNode }) {
  const url = mcpUrl(linkOrigin())
  return (
    <>
      <SettingsCard title="MCP server" description="AI clients such as Claude, Codex and Grok can use tasks, docs, chat and mail through this address. Sign in with your Orbit account and select the workspace, projects and permissions.">
        <CodeBlock text={url} />
      </SettingsCard>
      <SettingsCard title="Connect a client" description="Run the command for your client in a terminal. Then sign in to Orbit in the browser, select the projects and permissions, then allow access.">
        <div className="flex flex-col gap-4">
          {mcpClientCommands(url).map((entry) => (
            <div key={entry.client} className="flex flex-col gap-1.5">
              <p className="text-[0.8125rem] font-medium text-foreground">{entry.client}</p>
              <CodeBlock text={entry.command} />
              <p className="text-xs text-muted-foreground">{entry.signIn}</p>
            </div>
          ))}
          <p className="text-xs text-muted-foreground">For a remote server, run claude mcp login orbit --no-browser or codex mcp login orbit --no-browser. Open the printed link in your browser, select “Client runs on a remote server”, then copy the callback URL into your terminal.</p>
          <p className="text-xs text-muted-foreground">{tokens}</p>
        </div>
      </SettingsCard>
    </>
  )
}

function CodeBlock({ text }: { text: string }) {
  return (
    <div className="group relative rounded-md bg-muted/50 py-2.5 pr-20 pl-3">
      <pre className="font-mono text-xs leading-5 break-all whitespace-pre-wrap text-foreground">{text}</pre>
      <CopyCodeButton getText={() => text} className="absolute top-1.5 right-1.5" />
    </div>
  )
}
