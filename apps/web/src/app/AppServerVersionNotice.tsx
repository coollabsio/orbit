import { useEffect } from 'react'
import { toast } from 'sonner'
import { Button } from '@/components/ui/button'
import { useAuthOptions } from '@/features/auth/api'
import { serverIsOlder, serverLabel } from '@/lib/orbitApp'
import { useOrbitAppInfo } from '@/lib/useOrbitAppInfo'

const DISMISSED_KEY = 'orbit-app:old-server-dismissed'

/**
 * In the Orbit app, which embeds its own copy of this web app: tells the user once when the server runs an older Orbit
 * than that copy, so features it lacks may fail. Dismissing it lasts until the server, its version or the app's
 * changes. The server's version is `version` of `/api/v1/auth/options` (every release since 0.4.0).
 */
export function AppServerVersionNotice() {
  const info = useOrbitAppInfo()
  const options = useAuthOptions()
  const server = info.data?.server
  const web = info.data?.web ?? ''
  const raw: unknown = options.data ? (options.data as { version?: unknown }).version : undefined
  const version = typeof raw === 'string' && raw ? raw : null
  const loaded = info.isSuccess && options.isSuccess

  useEffect(() => {
    if (!loaded || !server || !serverIsOlder(version, web)) return
    const key = `${server} ${version ?? '-'} ${web}`
    if (localStorage.getItem(DISMISSED_KEY) === key) return
    const id = 'orbit-app-old-server'
    toast(version ? `${serverLabel(server)} runs Orbit ${version}` : `${serverLabel(server)} runs an older Orbit`, {
      id,
      description: `This app is made for Orbit ${web}. Ask the server's admin to update it: until then, some features may not work.`,
      duration: Infinity,
      action: (
        <Button size="xs" variant="outline" className="ml-auto" onClick={() => {
          localStorage.setItem(DISMISSED_KEY, key)
          toast.dismiss(id)
        }}>
          Dismiss
        </Button>
      ),
    })
  }, [loaded, server, version, web])

  return null
}
