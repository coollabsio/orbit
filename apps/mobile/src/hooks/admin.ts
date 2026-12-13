/** The Admin screens' queries and writes, over `data/admin-api.ts`, with the web's keys and refreshes. */
import { keepPreviousData, useInfiniteQuery, useMutation, useQuery, useQueryClient } from '@tanstack/react-query'

import { accountKeys } from '../data/account-api'
import * as admin from '../data/admin-api'
import { keys } from '../data/keys'
import { useOrbit } from '../orbit-context'

export function useAdminUsers(search: string) {
  const { client } = useOrbit()
  return useInfiniteQuery({
    queryKey: admin.adminKeys.users(search),
    queryFn: ({ pageParam }) => admin.adminUsers(client, search, pageParam),
    initialPageParam: undefined as string | undefined,
    getNextPageParam: (last) => last.next ?? undefined,
    // like the web, nobody is listed until a search
    enabled: search !== '',
    // the list stays while the next search loads
    placeholderData: keepPreviousData,
  })
}

/** The Overview card's counts: accounts and, on Orbit Cloud, ongoing and expired trials. */
export function useAdminUserSummary() {
  const { client } = useOrbit()
  return useQuery({ queryKey: admin.adminKeys.userSummary, queryFn: () => admin.adminUserSummary(client) })
}

/** The drawer's "Update available" row. Admins only: pass `enabled` false for other users. */
export function useUpdateStatus(enabled: boolean) {
  const { client } = useOrbit()
  // the server asks the CDN at most once a day; an hour here keeps the requests few
  return useQuery({ queryKey: admin.adminKeys.update, queryFn: () => admin.updateStatus(client), enabled, staleTime: 60 * 60 * 1000, retry: false })
}

/** The open instance alerts: the drawer's "N alerts" row and Admin → Alerts. Admins only: pass `enabled` false for other users. */
export function useAdminAlerts(enabled = true) {
  const { client } = useOrbit()
  return useQuery({ queryKey: admin.adminKeys.alerts, queryFn: () => admin.adminAlerts(client), enabled, staleTime: 5 * 60 * 1000, refetchInterval: 5 * 60 * 1000, retry: false })
}

export function useDismissAdminAlert() {
  const { client } = useOrbit()
  const queryClient = useQueryClient()
  return useMutation({
    mutationFn: (kind: admin.AlertKind) => admin.dismissAdminAlert(client, kind),
    onSettled: () => void queryClient.invalidateQueries({ queryKey: admin.adminKeys.alerts }),
  })
}

export function useAuditEvents() {
  const { client } = useOrbit()
  return useInfiniteQuery({
    queryKey: admin.adminKeys.audit,
    queryFn: ({ pageParam }) => admin.auditEvents(client, pageParam),
    initialPageParam: undefined as string | undefined,
    getNextPageParam: (last) => last.next ?? undefined,
  })
}

export function useBackups() {
  const { client } = useOrbit()
  return useQuery({ queryKey: admin.adminKeys.backups, queryFn: () => admin.backups(client) })
}

/** Create and delete a backup; both refresh the list. */
export function useBackupWrites() {
  const { client } = useOrbit()
  const queryClient = useQueryClient()
  const onSettled = () => void queryClient.invalidateQueries({ queryKey: admin.adminKeys.backups })
  return {
    create: useMutation({ mutationFn: () => admin.createBackup(client), onSettled }),
    remove: useMutation({ mutationFn: (backupId: string) => admin.deleteBackup(client, backupId), onSettled }),
  }
}

export function useBackupWorkspaces(backupId: string) {
  const { client } = useOrbit()
  return useQuery({ queryKey: admin.adminKeys.backupWorkspaces(backupId), queryFn: () => admin.backupWorkspaces(client, backupId), staleTime: Infinity })
}

/** A backup workspace's pages or tasks; `workspaceId: null` waits for a workspace. */
export function useBackupItems(backupId: string, workspaceId: string | null, kind: admin.BackupItemKind, search: string) {
  const { client } = useOrbit()
  return useQuery({
    queryKey: admin.adminKeys.backupItems(backupId, workspaceId ?? '', kind, search),
    queryFn: () => admin.backupItems(client, backupId, workspaceId!, kind, search),
    enabled: workspaceId !== null,
    // a backup does not change; the list stays while the next search loads
    staleTime: Infinity,
    placeholderData: keepPreviousData,
  })
}

export function useRestoreBackupItem(backupId: string) {
  const { client } = useOrbit()
  const queryClient = useQueryClient()
  return useMutation({
    mutationFn: ({ workspaceId, body }: { workspaceId: string; body: Parameters<typeof admin.restoreBackupItem>[3] }) => admin.restoreBackupItem(client, backupId, workspaceId, body),
    // the copy is a new page or task of the live workspace
    onSuccess: (_, { workspaceId }) => {
      void queryClient.invalidateQueries({ queryKey: keys.pages(workspaceId) })
      void queryClient.invalidateQueries({ queryKey: keys.tasks(workspaceId) })
    },
  })
}

export function useJobLimits() {
  const { client } = useOrbit()
  return useQuery({ queryKey: admin.adminKeys.jobs, queryFn: () => admin.jobLimits(client) })
}

export function useSaveJobLimits() {
  const { client } = useOrbit()
  const queryClient = useQueryClient()
  return useMutation({
    mutationFn: (body: Parameters<typeof admin.saveJobLimits>[1]) => admin.saveJobLimits(client, body),
    onSuccess: (kinds) => queryClient.setQueryData(admin.adminKeys.jobs, kinds),
    onSettled: () => void queryClient.invalidateQueries({ queryKey: admin.adminKeys.audit }),
  })
}

/** The Users menu's writes. Each refreshes every users list and the audit log. */
export function useAdminUserWrites() {
  const { client } = useOrbit()
  const queryClient = useQueryClient()
  const audit = () => void queryClient.invalidateQueries({ queryKey: admin.adminKeys.audit })
  const onSettled = () => {
    void queryClient.invalidateQueries({ queryKey: ['admin', 'users'] })
    audit()
  }
  return {
    suspend: useMutation({ mutationFn: ({ userId, suspended }: { userId: string; suspended: boolean }) => admin.setSuspended(client, userId, suspended), onSettled }),
    setAdmin: useMutation({ mutationFn: ({ userId, isAdmin }: { userId: string; isAdmin: boolean }) => admin.setAdmin(client, userId, isAdmin), onSettled }),
    resetTwoFactor: useMutation({ mutationFn: (userId: string) => admin.clearTwoFactor(client, userId), onSettled }),
    recoveryLink: useMutation({ mutationFn: (userId: string) => admin.recoveryLink(client, userId), onSettled: audit }),
    changeEmail: useMutation({ mutationFn: ({ userId, email }: { userId: string; email: string }) => admin.changeEmail(client, userId, email), onSettled }),
  }
}

/** The instance settings of the General and Storage pages; polls while files move or images compress. */
export function useInstanceSettings() {
  const { client } = useOrbit()
  return useQuery({
    queryKey: admin.adminKeys.settings,
    queryFn: () => admin.instanceSettings(client),
    refetchInterval: (query) => admin.settingsPollInterval(query.state.data?.storage),
  })
}

/**
 * A settings write: it answers with the whole settings, and the sign-in options follow from them. `refresh` names
 * other queries that follow from the change.
 */
function useSettingsWrite<T>(write: (client: ReturnType<typeof useOrbit>['client'], input: T) => Promise<admin.InstanceSettingsView>, refresh?: readonly unknown[]) {
  const { client } = useOrbit()
  const queryClient = useQueryClient()
  return useMutation({
    mutationFn: (input: T) => write(client, input),
    onSuccess: (settings) => {
      queryClient.setQueryData(admin.adminKeys.settings, settings)
      void queryClient.invalidateQueries({ queryKey: accountKeys.authOptions })
      // the custom page lists carry the custom page policy
      void queryClient.invalidateQueries({ queryKey: ['custom-pages'] })
      if (refresh) void queryClient.invalidateQueries({ queryKey: refresh })
    },
  })
}

export const useSetRegistration = () => useSettingsWrite(admin.setRegistration)
export const useSetOidcProvision = () => useSettingsWrite(admin.setOidcProvision)
export const useSetCustomPagePolicy = () => useSettingsWrite(admin.setCustomPagePolicy)
export const useSaveSmtp = () => useSettingsWrite(admin.saveSmtp)
export const useRemoveSmtp = () => useSettingsWrite((client, _: void) => admin.removeSmtp(client))
export const useSaveSignInProvider = () => useSettingsWrite(admin.saveSignInProvider)
export const useRemoveSignInProvider = () => useSettingsWrite(admin.removeSignInProvider)
// the KLIPY key turns the composer's GIFs and stickers on or off: every `['chat-klipy', …]` query refetches
export const useSaveKlipy = () => useSettingsWrite(admin.saveKlipy, ['chat-klipy'])
export const useRemoveKlipy = () => useSettingsWrite((client, _: void) => admin.removeKlipy(client), ['chat-klipy'])
export const useSaveLimits = () => useSettingsWrite(admin.saveLimits)
export const useSaveS3 = () => useSettingsWrite(admin.saveS3)
export const useRemoveS3 = () => useSettingsWrite((client, _: void) => admin.removeS3(client))
export const useSaveStorageOptions = () => useSettingsWrite(admin.saveStorageOptions)
export const useStartImageCompression = () => useSettingsWrite((client, _: void) => admin.startImageCompression(client))

export function useSendTestEmail() {
  const { client } = useOrbit()
  return useMutation({ mutationFn: () => admin.sendTestEmail(client) })
}
