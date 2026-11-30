import { ProviderConnections } from '../../../../../components/settings/mail/ProviderConnections'
import { AdminShell } from '../../../../../components/settings/Shell'
import { useAdminMail } from '../../../../../hooks/admin-mail'
import { useMailProviders, useMailSendRoutes } from '../../../../../hooks/mail-domains'

/** The web's Admin → Mail → Providers: the server's incoming providers and outgoing routes, which every workspace can use. */
export default function AdminMailProvidersScreen() {
  const admin = useAdminMail()
  const providers = useMailProviders('instance')
  const routes = useMailSendRoutes('instance')
  return (
    <AdminShell onRefresh={() => Promise.all([admin.refetch(), providers.refetch(), routes.refetch()])}>
      {/* the host name fills the SPF of a direct route; the list itself does not wait for it */}
      <ProviderConnections scope="instance" hostname={admin.data?.hostname} />
    </AdminShell>
  )
}
