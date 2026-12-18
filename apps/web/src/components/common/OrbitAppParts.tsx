import { useMutation, useQuery, useQueryClient } from '@tanstack/react-query'
import { toast } from 'sonner'
import { queryKeys } from '@/api/queryKeys'
import { Button } from '@/components/ui/button'
import { APP_SERVER_PAGE, enableAppPush, orbitAppInfo, serverLabel } from '@/lib/orbitApp'

function useOrbitAppInfo() {
  return useQuery({ queryKey: ['orbit-app-info'], queryFn: orbitAppInfo, staleTime: Infinity })
}

/** The sign-in page's server row in the Orbit app, with the link to the app's page that changes it. */
export function AppServerLink() {
  const info = useOrbitAppInfo()
  return (
    <p className="text-center text-[0.8125rem] text-muted-foreground">
      {info.data ? <>Server: <span className="font-medium text-foreground">{serverLabel(info.data.server)}</span> · </> : null}
      {/* A page of the app, not of this router: a full load. */}
      <a href={APP_SERVER_PAGE} className="font-medium text-foreground">Change server</a>
    </p>
  )
}

/** "This device" of the Notifications page in the Orbit app: the app's push (APNs or Firebase), not Web Push. */
export function AppPushDevice() {
  const info = useOrbitAppInfo()
  const queryClient = useQueryClient()
  const enable = useMutation({
    mutationFn: enableAppPush,
    onSuccess: () => toast('Notifications are on for this device.'),
    onError: (error) => toast.error(error instanceof Error && error.message ? error.message : 'Could not turn on notifications. Try again.'),
    onSettled: () => void queryClient.invalidateQueries({ queryKey: queryKeys.pushDevices }),
  })

  if (info.isPending) return <p className="text-sm text-muted-foreground" role="status">Checking this device…</p>
  if (info.data?.push) return <p className="text-sm text-muted-foreground">{info.data.push}</p>
  return (
    <div className="flex flex-wrap items-center justify-between gap-3">
      <p className="text-sm text-muted-foreground">Get notifications from the Orbit app on this device.</p>
      <Button type="button" disabled={enable.isPending} onClick={() => enable.mutate()}>Turn on notifications</Button>
    </div>
  )
}
