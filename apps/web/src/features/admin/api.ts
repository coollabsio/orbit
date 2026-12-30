import { keepPreviousData, useInfiniteQuery, useMutation, useQuery, useQueryClient } from '@tanstack/react-query'
import { apiClient } from '@/api/client'
import { queryKeys } from '@/api/queryKeys'
import { callIceTest, getCallSettings, saveCallSettings, changeUserEmail, dismissAdminAlert, getAdminUserSummary, listAdminAlerts, getUpdateStatus, createBackup, createRecoveryLink, deleteBackup, getInstanceSettings, getJobLimits, saveJobLimits, listAdminUsers, listBackupItems, listBackups, listBackupWorkspaces, restoreBackupItem, listGlobalAudit, removeKlipy, removeS3, removeSignInProvider, removeSmtp, resetTwoFactor, saveKlipy, saveLimits, saveS3, saveSignInProvider, saveStorageOptions, setInstanceAdmin, startImageCompression, saveSmtp, sendTestEmail, setAccountSuspension, setOidcProvision, setCustomPagePolicy, setRegistration } from '@orbit/api/generated/sdk.gen'
import type { AlertKind, CallSettingsBody, BackupItemKind, CustomPagePolicyBody, InstanceSettingsView, JobLimitsBody, KlipyBody, LimitsBody, Provider, S3Body, SignInProviderBody, SmtpBody, StorageOptionsBody } from '@orbit/api/generated/types.gen'

/** How many results the user search shows; more matches ask for a longer search. */
export const ADMIN_USER_RESULTS = 20

/** The first accounts whose name or email contains `search`, and whether more match. Asks nothing while `search` is empty. Admins only. */
export function useAdminUsers(search: string) {
  return useQuery({
    queryKey: [...queryKeys.adminUsers, search],
    queryFn: async () => {
      const { data } = await listAdminUsers({ client: apiClient, throwOnError: true, query: { q: search, limit: ADMIN_USER_RESULTS } })
      return { users: data.items, more: data.next_cursor != null }
    },
    enabled: search !== '',
    placeholderData: keepPreviousData,
  })
}

/** The number of accounts, of daily, weekly and monthly active users and, on Orbit Cloud, of ongoing and expired trials. Admins only. */
export function useAdminUserSummary() {
  return useQuery({
    queryKey: queryKeys.adminUserSummary,
    queryFn: async () => (await getAdminUserSummary({ client: apiClient, throwOnError: true })).data,
  })
}

/** A newer Orbit release (`latest_version`, `release_url`), when the server found one. Admins only: pass `enabled` false for other users. */
export function useUpdateStatus(enabled: boolean) {
  return useQuery({
    queryKey: queryKeys.adminUpdate,
    queryFn: async () => (await getUpdateStatus({ client: apiClient, throwOnError: true })).data,
    enabled,
    // the server asks the CDN at most once a day; an hour here keeps the requests few
    staleTime: 60 * 60 * 1000,
    retry: false,
  })
}

/** Open instance problems (failed certificate renewal or backup, …), newest first. Installation admins only: pass `enabled` false for other users. */
export function useAdminAlerts(enabled: boolean) {
  return useQuery({
    queryKey: queryKeys.adminAlerts,
    queryFn: async () => (await listAdminAlerts({ client: apiClient, throwOnError: true })).data,
    enabled,
    refetchInterval: 5 * 60 * 1000,
    refetchOnWindowFocus: true,
    retry: false,
  })
}

/** Ends an alert now; it opens again when the problem is still there. */
export function useDismissAdminAlert() {
  const queryClient = useQueryClient()
  return useMutation({
    mutationFn: async (kind: AlertKind) => {
      await dismissAdminAlert({ client: apiClient, throwOnError: true, path: { kind } })
    },
    onSettled: () => queryClient.invalidateQueries({ queryKey: queryKeys.adminAlerts }),
  })
}

export function useSetSuspension() {
  const queryClient = useQueryClient()
  return useMutation({
    mutationFn: async ({ userId, suspended }: { userId: string; suspended: boolean }) => {
      await setAccountSuspension({ client: apiClient, throwOnError: true, path: { user_id: userId }, body: { suspended } })
    },
    onSettled: () => Promise.all([
      queryClient.invalidateQueries({ queryKey: queryKeys.adminUsers }),
      queryClient.invalidateQueries({ queryKey: queryKeys.adminAudit }),
    ]),
  })
}

export function useSetInstanceAdmin() {
  const queryClient = useQueryClient()
  return useMutation({
    mutationFn: async ({ userId, admin }: { userId: string; admin: boolean }) => {
      await setInstanceAdmin({ client: apiClient, throwOnError: true, path: { user_id: userId }, body: { admin } })
    },
    onSettled: () => Promise.all([
      queryClient.invalidateQueries({ queryKey: queryKeys.adminUsers }),
      queryClient.invalidateQueries({ queryKey: queryKeys.adminAudit }),
    ]),
  })
}

/** Turns off the authenticator app of someone who lost it and their recovery codes. */
export function useResetTwoFactor() {
  const queryClient = useQueryClient()
  return useMutation({
    mutationFn: async (userId: string) => {
      await resetTwoFactor({ client: apiClient, throwOnError: true, path: { user_id: userId } })
    },
    onSettled: () => Promise.all([
      queryClient.invalidateQueries({ queryKey: queryKeys.adminUsers }),
      queryClient.invalidateQueries({ queryKey: queryKeys.adminAudit }),
    ]),
  })
}

export function useCreateRecoveryLink() {
  const queryClient = useQueryClient()
  return useMutation({
    mutationFn: async (userId: string) => {
      const { data } = await createRecoveryLink({ client: apiClient, throwOnError: true, path: { user_id: userId } })
      return data
    },
    onSettled: () => queryClient.invalidateQueries({ queryKey: queryKeys.adminAudit }),
  })
}

/** Changes an account's email at once, with no confirmation email; the account is signed out everywhere. */
export function useChangeUserEmail() {
  const queryClient = useQueryClient()
  return useMutation({
    mutationFn: async ({ userId, email }: { userId: string; email: string }) => {
      await changeUserEmail({ client: apiClient, throwOnError: true, path: { user_id: userId }, body: { email } })
    },
    onSettled: () => Promise.all([
      queryClient.invalidateQueries({ queryKey: queryKeys.adminUsers }),
      queryClient.invalidateQueries({ queryKey: queryKeys.adminAudit }),
      // An admin may change their own email here.
      queryClient.invalidateQueries({ queryKey: queryKeys.currentUser }),
    ]),
  })
}

/** Security events of every workspace, newest first, in cursor pages. */
export function useGlobalAudit() {
  return useInfiniteQuery({
    queryKey: queryKeys.adminAudit,
    initialPageParam: undefined as string | undefined,
    queryFn: async ({ pageParam }) => {
      const { data } = await listGlobalAudit({ client: apiClient, throwOnError: true, query: { cursor: pageParam } })
      return data
    },
    getNextPageParam: (last) => last.next_cursor ?? undefined,
    select: (data) => data.pages.flatMap((page) => page.items),
  })
}

export function useBackups() {
  return useQuery({
    queryKey: queryKeys.backups,
    queryFn: async () => {
      const { data } = await listBackups({ client: apiClient, throwOnError: true })
      return data.items
    },
  })
}

export function useCreateBackup() {
  const queryClient = useQueryClient()
  return useMutation({
    mutationFn: async () => {
      const { data } = await createBackup({ client: apiClient, throwOnError: true })
      if (!data) throw new Error('Backup response was empty.')
      return data
    },
    onSettled: () => queryClient.invalidateQueries({ queryKey: queryKeys.backups }),
  })
}

export function useDeleteBackup() {
  const queryClient = useQueryClient()
  return useMutation({
    mutationFn: async (backupId: string) => {
      await deleteBackup({ client: apiClient, throwOnError: true, path: { backup_id: backupId } })
    },
    onSettled: () => queryClient.invalidateQueries({ queryKey: queryKeys.backups }),
  })
}

/** Workspaces in a backup. The first request for a backup in S3 waits while the server downloads and checks it. */
export function useBackupWorkspaces(backupId: string) {
  return useQuery({
    queryKey: [...queryKeys.backups, backupId, 'workspaces'],
    queryFn: async () => {
      const { data } = await listBackupWorkspaces({ client: apiClient, throwOnError: true, path: { backup_id: backupId } })
      return data.items
    },
    // A backup never changes.
    staleTime: Infinity,
  })
}

/** Pages or tasks of one workspace in a backup, newest first; `search` matches part of the title. */
export function useBackupItems(backupId: string, workspaceId: string | null, kind: BackupItemKind, search: string) {
  return useQuery({
    queryKey: [...queryKeys.backups, backupId, 'workspaces', workspaceId, kind, search],
    queryFn: async () => {
      const { data } = await listBackupItems({ client: apiClient, throwOnError: true, path: { backup_id: backupId, workspace_id: workspaceId! }, query: { kind, q: search || undefined } })
      return data.items
    },
    enabled: workspaceId !== null,
    staleTime: Infinity,
    placeholderData: keepPreviousData,
  })
}

/** Copies a page (and, if asked, its sub-pages) or a task from a backup into the live workspace. */
export function useRestoreBackupItem(backupId: string, workspaceId: string) {
  return useMutation({
    mutationFn: async (body: { kind: BackupItemKind; id: string; include_children: boolean }) => {
      const { data } = await restoreBackupItem({ client: apiClient, throwOnError: true, path: { backup_id: backupId, workspace_id: workspaceId }, body })
      return data
    },
  })
}

export function useInstanceSettings() {
  return useQuery({
    queryKey: queryKeys.adminSettings,
    queryFn: async () => {
      const { data } = await getInstanceSettings({ client: apiClient, throwOnError: true })
      return data
    },
    // Shows the progress while attachment files move between this server and S3, or images are compressed.
    refetchInterval: (query) => {
      const storage = query.state.data?.storage
      if (storage?.checking) return 1000
      if (storage?.image_compression?.running) return 2000
      return storage?.files_to_move ? 5000 : false
    },
  })
}

/** Each settings write answers with the whole settings; the sign-in options follow from them. */
function useSettingsWrite<T>(write: (input: T) => Promise<InstanceSettingsView>) {
  const queryClient = useQueryClient()
  return useMutation({
    mutationFn: write,
    onSuccess: (settings) => {
      queryClient.setQueryData(queryKeys.adminSettings, settings)
      void queryClient.invalidateQueries({ queryKey: queryKeys.authOptions })
    },
  })
}

export function useSetRegistration() {
  return useSettingsWrite(async (open: boolean) => {
    const { data } = await setRegistration({ client: apiClient, throwOnError: true, body: { open } })
    return data
  })
}

export function useSetCustomPagePolicy() {
  return useSettingsWrite(async (body: CustomPagePolicyBody) => {
    const { data } = await setCustomPagePolicy({ client: apiClient, throwOnError: true, body })
    return data
  })
}

export function useSetOidcProvision() {
  return useSettingsWrite(async (on: boolean) => {
    const { data } = await setOidcProvision({ client: apiClient, throwOnError: true, body: { on } })
    return data
  })
}

export function useSaveSmtp() {
  return useSettingsWrite(async (body: SmtpBody) => {
    const { data } = await saveSmtp({ client: apiClient, throwOnError: true, body })
    return data
  })
}

export function useRemoveSmtp() {
  return useSettingsWrite(async () => {
    const { data } = await removeSmtp({ client: apiClient, throwOnError: true })
    return data
  })
}

export function useSendTestEmail() {
  return useMutation({
    mutationFn: async () => {
      await sendTestEmail({ client: apiClient, throwOnError: true })
    },
  })
}

export function useSaveS3() {
  return useSettingsWrite(async (body: S3Body) => {
    const { data } = await saveS3({ client: apiClient, throwOnError: true, body })
    return data
  })
}

export function useRemoveS3() {
  return useSettingsWrite(async () => {
    const { data } = await removeS3({ client: apiClient, throwOnError: true })
    return data
  })
}

/**
 * Saves or removes the KLIPY API key. Chat asks again whether GIFs and stickers are on (`queryKeys.klipy`), so the
 * composer shows or hides its GIF button without a reload.
 */
function useKlipyWrite<T>(write: (input: T) => Promise<InstanceSettingsView>) {
  const queryClient = useQueryClient()
  return useMutation({
    mutationFn: write,
    onSuccess: (settings) => {
      queryClient.setQueryData(queryKeys.adminSettings, settings)
      void queryClient.invalidateQueries({ queryKey: queryKeys.klipy.all })
    },
  })
}

export function useSaveKlipy() {
  return useKlipyWrite(async (body: KlipyBody) => {
    const { data } = await saveKlipy({ client: apiClient, throwOnError: true, body })
    return data
  })
}

export function useRemoveKlipy() {
  return useKlipyWrite(async () => {
    const { data } = await removeKlipy({ client: apiClient, throwOnError: true })
    return data
  })
}

/** Saves a Google or GitHub client; an empty `client_secret` keeps the saved one. */
export function useSaveSignInProvider() {
  return useSettingsWrite(async ({ provider, body }: { provider: Provider; body: SignInProviderBody }) => {
    const { data } = await saveSignInProvider({ client: apiClient, throwOnError: true, path: { provider }, body })
    return data
  })
}

export function useRemoveSignInProvider() {
  return useSettingsWrite(async (provider: Provider) => {
    const { data } = await removeSignInProvider({ client: apiClient, throwOnError: true, path: { provider } })
    return data
  })
}

export function useSaveStorageOptions() {
  return useSettingsWrite(async (body: StorageOptionsBody) => {
    const { data } = await saveStorageOptions({ client: apiClient, throwOnError: true, body })
    return data
  })
}

export function useSaveLimits() {
  return useSettingsWrite(async (body: LimitsBody) => {
    const { data } = await saveLimits({ client: apiClient, throwOnError: true, body })
    return data
  })
}

export function useStartImageCompression() {
  return useSettingsWrite(async () => {
    const { data } = await startImageCompression({ client: apiClient, throwOnError: true })
    return data
  })
}

/** How many background jobs of each kind customers start may run at once. */
export function useJobLimits() {
  return useQuery({
    queryKey: queryKeys.adminJobLimits,
    queryFn: async () => {
      const { data } = await getJobLimits({ client: apiClient, throwOnError: true })
      return data
    },
  })
}

export function useSaveJobLimits() {
  const queryClient = useQueryClient()
  return useMutation({
    mutationFn: async (body: JobLimitsBody) => {
      const { data } = await saveJobLimits({ client: apiClient, throwOnError: true, body })
      return data
    },
    onSuccess: (limits) => queryClient.setQueryData(queryKeys.adminJobLimits, limits),
    onSettled: () => queryClient.invalidateQueries({ queryKey: queryKeys.adminAudit }),
  })
}

/** Admin → Calls: the call settings, the TURN address and ports, and the open calls. */
export function useCallSettings() {
  return useQuery({
    queryKey: [...queryKeys.adminSettings, 'calls'],
    queryFn: async () => (await getCallSettings({ client: apiClient, throwOnError: true })).data,
    refetchInterval: 15_000,
  })
}

export function useSaveCallSettings() {
  const queryClient = useQueryClient()
  return useMutation({
    mutationFn: async (body: CallSettingsBody) => (await saveCallSettings({ client: apiClient, throwOnError: true, body })).data,
    onSuccess: (view) => {
      queryClient.setQueryData([...queryKeys.adminSettings, 'calls'], view)
      // The call buttons and call settings follow `calls_enabled` of the auth options.
      void queryClient.invalidateQueries({ queryKey: queryKeys.authOptions })
    },
  })
}

/** The STUN and TURN servers a device of the root user gets now, for the TURN test. */
export async function fetchIceTestServers() {
  return (await callIceTest({ client: apiClient, throwOnError: true })).data
}
