import { keepPreviousData, useInfiniteQuery, useQueries, useQuery, useQueryClient } from '@tanstack/react-query'
import { apiClient } from '@/api/client'
import {
  checkMailDraft,
  getMailDraftFile,
  createMailViewUrl,
  getMailAdmin,
  getMailCertificate,
  getMailboxVacation,
  getMailDraft,
  getMailSendPolicy,
  getMailSettings,
  getMailSignature,
  getMailCounts,
  getMailDomain,
  getMailMe,
  getMailTestAddress,
  downloadMailMessage,
  getMailThread,
  listFailedMailReceipts,
  listFromAddresses,
  listInstanceMailProviders,
  listInstanceMailSendRoutes,
  listMailDrafts,
  listMailOutbound,
  listMailSnippets,
  listMailSendPolicies,
  getMailSendTiers,
  listMailSuppressions,
  listWorkspaceMailSendRoutes,
  searchMailContacts,
  listWorkspaceMailProviders,
  listMailboxes,
  listMailDomains,
  listMailLabels,
  listMailThreads,
  previewPersonalMailboxes,
  searchMail,
} from '@orbit/api/generated/sdk.gen'
import type { MailDomain, MailNamePattern, MailSuppressionPage, MailThreadPage } from '@orbit/api/generated/types.gen'
import { queryKeys } from '@/api/queryKeys'
import { useContext } from 'react'
import { useWorkspace, WorkspaceContext } from '@/features/workspaces/workspaceContext'
import { mailKeys, type OutboundView, type ThreadFilter } from './keys'
import { useMailEnabled } from '@/features/mail/enabled'

/** Lists, threads and counts stay current through the `mail` live topic (`emitMailEvent`). */
const LIVE_STALE_MS = 5 * 60_000
/** A view URL works for 5 minutes; a frame that mounts later needs a new one. */
const VIEW_URL_STALE_MS = 4 * 60_000
/** The test message card asks for the result this often while it waits. */
const TEST_POLL_MS = 3000

function required<T>(data: T | undefined): T {
  if (data === undefined) throw new Error('The server sent an empty response.')
  return data
}

const useWorkspaceId = () => useWorkspace().workspace.id
/** The Admin pages can run without a workspace (an operator with none): instance hooks must not need one. */
const useOptionalWorkspaceId = () => useContext(WorkspaceContext)?.workspace.id ?? ''

const flatten = (data: { pages: MailThreadPage[] }) => data.pages.flatMap((page) => page.items)

/** The mailboxes (with their inbox unread count) and labels the user reads, and whether they manage mail. */
export function useMailMe() {
  const workspaceId = useWorkspaceId()
  return useQuery({
    queryKey: mailKeys.me(workspaceId),
    queryFn: async () => required((await getMailMe({ client: apiClient, path: { workspace_id: workspaceId }, throwOnError: true })).data),
  })
}

/** A folder or label list, newest first, in cursor pages; `data` is the rows of every loaded page. */
export function useThreads(filter: ThreadFilter, enabled = true) {
  const workspaceId = useWorkspaceId()
  return useInfiniteQuery({
    queryKey: mailKeys.threads(workspaceId, filter),
    initialPageParam: undefined as string | undefined,
    queryFn: async ({ pageParam }) => {
      const { data } = await listMailThreads({
        client: apiClient,
        path: { workspace_id: workspaceId },
        query: {
          mailbox_id: filter.mailboxId,
          folder: filter.folder,
          label_id: filter.labelId,
          starred: filter.starred || undefined,
          sent: filter.sent || undefined,
          unread: filter.unread || undefined,
          cursor: pageParam,
        },
        throwOnError: true,
      })
      return required(data)
    },
    getNextPageParam: (last) => last.cursor ?? undefined,
    select: flatten,
    enabled,
    staleTime: LIVE_STALE_MS,
  })
}

/** A search with the operators of `parse_query`; idle while `query` is blank. */
export function useMailSearch(query: string, relevant = false) {
  const workspaceId = useWorkspaceId()
  const q = query.trim()
  return useInfiniteQuery({
    queryKey: [...mailKeys.search(workspaceId, q), relevant ? 'relevant' : 'newest'],
    initialPageParam: undefined as string | undefined,
    queryFn: async ({ pageParam }) =>
      required((await searchMail({ client: apiClient, path: { workspace_id: workspaceId }, query: { q, cursor: pageParam, ...(relevant ? { relevant: true } : {}) }, throwOnError: true })).data),
    getNextPageParam: (last) => last.cursor ?? undefined,
    select: flatten,
    enabled: q !== '',
    placeholderData: keepPreviousData,
    staleTime: LIVE_STALE_MS,
  })
}

/** A thread with its messages, oldest first. */
export function useThread(threadId: string | null | undefined) {
  const workspaceId = useWorkspaceId()
  return useQuery({
    queryKey: mailKeys.thread(workspaceId, threadId ?? ''),
    queryFn: async () =>
      required((await getMailThread({ client: apiClient, path: { workspace_id: workspaceId, thread_id: threadId! }, throwOnError: true })).data),
    enabled: Boolean(threadId),
    staleTime: LIVE_STALE_MS,
  })
}

/** Unread threads of each folder of each mailbox the user reads. */
export function useMailCounts(enabled = true) {
  const workspaceId = useWorkspaceId()
  return useQuery({
    enabled,
    queryKey: mailKeys.counts(workspaceId),
    queryFn: async () => required((await getMailCounts({ client: apiClient, path: { workspace_id: workspaceId }, throwOnError: true })).data),
    staleTime: LIVE_STALE_MS,
  })
}

/** Unread threads in the Inbox of every mailbox the user reads (the Mail badge, like a mail app's dock badge). */
export function useMailInboxUnread(): number {
  return useMailCounts(useMailEnabled()).data?.mailboxes.reduce((total, mailbox) => total + mailbox.inbox, 0) ?? 0
}

/**
 * The short-lived URL of a message's sandboxed view document (`{ url, expires_at }`). It is not read again while the
 * frame shows it (a new URL reloads the frame); a frame that mounts after 4 minutes gets a new one.
 */
export function useViewUrl(messageId: string | null | undefined, loadImages: boolean) {
  const workspaceId = useWorkspaceId()
  return useQuery({
    queryKey: mailKeys.viewUrl(workspaceId, messageId ?? '', loadImages),
    queryFn: async () =>
      required(
        (
          await createMailViewUrl({
            client: apiClient,
            path: { workspace_id: workspaceId, message_id: messageId! },
            body: { load_images: loadImages },
            throwOnError: true,
          })
        ).data,
      ),
    enabled: Boolean(messageId),
    staleTime: VIEW_URL_STALE_MS,
    gcTime: VIEW_URL_STALE_MS,
    refetchOnWindowFocus: false,
    refetchOnReconnect: false,
  })
}

/** **Show original**: the message as received, as text (at most `RAW_TEXT_CHARS`; the `.eml` download has it all). */
export const RAW_TEXT_CHARS = 1_000_000

export function useRawMessage(messageId: string | null | undefined) {
  const workspaceId = useWorkspaceId()
  return useQuery({
    queryKey: mailKeys.raw(workspaceId, messageId ?? ''),
    queryFn: async () => {
      const { data } = await downloadMailMessage({
        client: apiClient,
        path: { workspace_id: workspaceId, message_id: messageId! },
        parseAs: 'text',
        throwOnError: true,
      })
      const text = data as unknown as string
      return { text: text.slice(0, RAW_TEXT_CHARS), truncated: text.length > RAW_TEXT_CHARS }
    },
    enabled: Boolean(messageId),
    staleTime: Infinity,
    gcTime: 60_000,
  })
}

export function useMailDomains() {
  const workspaceId = useWorkspaceId()
  return useQuery({
    queryKey: mailKeys.domains(workspaceId),
    queryFn: async () => required((await listMailDomains({ client: apiClient, path: { workspace_id: workspaceId }, throwOnError: true })).data),
  })
}

/** One domain with its records; `refetchInterval` while a DNS check runs. */
/** `refetchInterval` may be a function of the cached domain and when it was read, to poll until a change shows. */
export function useMailDomain(
  domainId: string | null | undefined,
  refetchInterval: number | false | ((data: MailDomain | undefined, updatedAt: number) => number | false) = false,
) {
  const workspaceId = useWorkspaceId()
  return useQuery({
    queryKey: mailKeys.domain(workspaceId, domainId ?? ''),
    queryFn: async () =>
      required((await getMailDomain({ client: apiClient, path: { workspace_id: workspaceId, domain_id: domainId! }, throwOnError: true })).data),
    enabled: Boolean(domainId),
    refetchInterval:
      typeof refetchInterval === 'function'
        ? (query) => refetchInterval(query.state.data, query.state.dataUpdatedAt)
        : refetchInterval,
  })
}

/** Managers see every mailbox; members their own. */
export function useMailboxes() {
  const workspaceId = useWorkspaceId()
  return useQuery({
    queryKey: mailKeys.mailboxes(workspaceId),
    queryFn: async () => required((await listMailboxes({ client: apiClient, path: { workspace_id: workspaceId }, throwOnError: true })).data),
  })
}

/**
 * **Create a mailbox for each member**: the proposed address of each member without a personal mailbox, with the
 * conflicts marked. Read again when the domain or the pattern changes; idle without a domain.
 */
export function useBulkPersonalPreview(domainId: string | null | undefined, pattern: MailNamePattern) {
  const workspaceId = useWorkspaceId()
  return useQuery({
    queryKey: mailKeys.bulkPreview(workspaceId, domainId ?? '', pattern),
    queryFn: async () =>
      required(
        (
          await previewPersonalMailboxes({
            client: apiClient,
            path: { workspace_id: workspaceId },
            body: { domain_id: domainId!, pattern },
            throwOnError: true,
          })
        ).data,
      ),
    enabled: Boolean(domainId),
  })
}

export function useMailLabels() {
  const workspaceId = useWorkspaceId()
  return useQuery({
    queryKey: mailKeys.labels(workspaceId),
    queryFn: async () => required((await listMailLabels({ client: apiClient, path: { workspace_id: workspaceId }, throwOnError: true })).data),
  })
}

/** Messages that failed to file or are stuck (`{ count, receipts }`, newest 100). Managers only. */
export function useFailedReceipts() {
  const workspaceId = useWorkspaceId()
  return useQuery({
    queryKey: mailKeys.receipts(workspaceId),
    queryFn: async () =>
      required((await listFailedMailReceipts({ client: apiClient, path: { workspace_id: workspaceId }, throwOnError: true })).data),
  })
}

/** Whose providers: the root user's (Admin → Mail) or the workspace's, which also lists the instance ones. */
export type ProviderScope = 'instance' | 'workspace'

/** Mail providers with their setup (`{ providers, workspace_providers_enabled }`). */
export function useMailProviders(scope: ProviderScope) {
  const workspaceId = useOptionalWorkspaceId()
  return useQuery({
    queryKey: scope === 'instance' ? queryKeys.adminMailProviders : mailKeys.providers(workspaceId),
    queryFn: async () =>
      required(
        scope === 'instance'
          ? (await listInstanceMailProviders({ client: apiClient, throwOnError: true })).data
          : (await listWorkspaceMailProviders({ client: apiClient, path: { workspace_id: workspaceId }, throwOnError: true })).data,
      ),
  })
}

/** The Admin mail page: the switch, the listener, the certificate and the PTR check (looked up live). Root only. */
export function useAdminMail() {
  return useQuery({
    queryKey: queryKeys.adminMail,
    queryFn: async () => required((await getMailAdmin({ client: apiClient, throwOnError: true })).data),
  })
}

/**
 * The SMTP listener's certificate: its source, the pending ACME order and the last result. Root only. Asked for every
 * 3 s while an HTTP check or a DNS check through Cloudflare runs (both can outlast the request that started them).
 */
export function useMailCertificate() {
  const queryClient = useQueryClient()
  return useQuery({
    queryKey: queryKeys.adminMailCertificate,
    queryFn: async () => {
      const certificate = required((await getMailCertificate({ client: apiClient, throwOnError: true })).data)
      // a check that ended in the background changes the certificate step too
      const before = queryClient.getQueryData<typeof certificate>(queryKeys.adminMailCertificate)
      if (before?.pending && !certificate.pending) void queryClient.invalidateQueries({ queryKey: queryKeys.adminMail, exact: true })
      return certificate
    },
    refetchInterval: ({ state: { data } }) => (data?.pending && (data.pending.method === 'http' || data.dns_provider) ? TEST_POLL_MS : false),
  })
}

/** The result of a test address, asked for every 3 s while it waits for the message. */
export function useTestAddress(testId: string | null | undefined) {
  return useQuery({
    queryKey: queryKeys.adminMailTest(testId ?? ''),
    queryFn: async () => required((await getMailTestAddress({ client: apiClient, path: { test_id: testId! }, throwOnError: true })).data),
    enabled: Boolean(testId),
    refetchInterval: (query) => (query.state.data?.status === 'waiting' ? TEST_POLL_MS : false),
  })
}

/** The addresses the user can send as; with a thread, the one that received it first. Not-ready ones say why. */
export const fromAddressesQuery = (workspaceId: string, threadId?: string) => ({
  queryKey: mailKeys.fromAddresses(workspaceId, threadId),
  queryFn: async () =>
    required((await listFromAddresses({ client: apiClient, path: { workspace_id: workspaceId }, query: { thread_id: threadId }, throwOnError: true })).data),
})

export function useFromAddresses(threadId?: string) {
  const workspaceId = useWorkspaceId()
  return useQuery(fromAddressesQuery(workspaceId, threadId))
}

/** The user's drafts, all mailboxes or one. */
export const draftsQuery = (workspaceId: string, mailboxId?: string) => ({
  queryKey: mailKeys.drafts(workspaceId, mailboxId),
  queryFn: async () =>
    required((await listMailDrafts({ client: apiClient, path: { workspace_id: workspaceId }, query: { mailbox_id: mailboxId }, throwOnError: true })).data),
  staleTime: LIVE_STALE_MS,
})

export function useDrafts(mailboxId?: string, enabled = true) {
  const workspaceId = useWorkspaceId()
  return useQuery({ ...draftsQuery(workspaceId, mailboxId), enabled })
}

/** One draft. The editor owns the text while it is open: a read does not replace it, a 409 does (`useSaveDraft`). */
export function useDraft(draftId: string | null | undefined) {
  const workspaceId = useWorkspaceId()
  return useQuery({
    queryKey: mailKeys.draft(workspaceId, draftId ?? ''),
    queryFn: async () =>
      required((await getMailDraft({ client: apiClient, path: { workspace_id: workspaceId, draft_id: draftId! }, throwOnError: true })).data),
    enabled: Boolean(draftId),
    staleTime: Infinity,
  })
}

/** A draft as an approval of its send shows it: read again on each mount and after each mail event, never the editor's copy. */
const draftPreviewQuery = (workspaceId: string, draftId: string) => ({
  queryKey: mailKeys.draftPreview(workspaceId, draftId),
  queryFn: async () =>
    required((await getMailDraft({ client: apiClient, path: { workspace_id: workspaceId, draft_id: draftId }, throwOnError: true })).data),
  staleTime: 0,
  refetchOnMount: 'always' as const,
})

export function useDraftPreview(draftId: string) {
  const workspaceId = useWorkspaceId()
  return useQuery(draftPreviewQuery(workspaceId, draftId))
}

/** Whether every draft has been read since the approval showed and no read is under way: Approve waits for it. */
export function useDraftPreviewsReady(draftIds: string[]): boolean {
  const workspaceId = useWorkspaceId()
  return useQueries({
    queries: draftIds.map((id) => draftPreviewQuery(workspaceId, id)),
    combine: (results) => results.every((result) => result.isSuccess && result.isFetchedAfterMount && !result.isFetching),
  })
}

/** The check of a saved draft: which of its recipients are suppressed. */
export const draftCheckQuery = (workspaceId: string, draftId: string, recipients: string) => ({
  queryKey: mailKeys.draftCheck(workspaceId, draftId, recipients),
  queryFn: async () =>
    required((await checkMailDraft({ client: apiClient, path: { workspace_id: workspaceId, draft_id: draftId }, throwOnError: true })).data),
  staleTime: 60_000,
})

/**
 * Which recipients of the draft are suppressed, read again when `recipients` (the saved ones, sorted and joined)
 * change; idle without recipients.
 */
export function useDraftCheck(draftId: string, recipients: string) {
  const workspaceId = useWorkspaceId()
  return useQuery({ ...draftCheckQuery(workspaceId, draftId, recipients), enabled: recipients !== '', placeholderData: keepPreviousData })
}

/** The bytes of an uploaded draft file (the preview of an inline image). */
export async function fetchDraftFile(workspaceId: string, draftId: string, fileId: string): Promise<Blob> {
  const { data } = await getMailDraftFile({
    client: apiClient,
    path: { workspace_id: workspaceId, draft_id: draftId, file_id: fileId },
    parseAs: 'blob',
    throwOnError: true,
  })
  return data as unknown as Blob
}

/** Scheduled or waiting (outbox) messages of the user (of one mailbox, or all), with why they wait; live through `thread.updated`. */
export function useOutbound(view: OutboundView, mailboxId?: string, enabled = true) {
  const workspaceId = useWorkspaceId()
  return useQuery({
    enabled,
    queryKey: mailKeys.outbound(workspaceId, view, mailboxId),
    queryFn: async () =>
      required(
        (await listMailOutbound({ client: apiClient, path: { workspace_id: workspaceId }, query: { view, mailbox_id: mailboxId }, throwOnError: true })).data,
      ),
    staleTime: LIVE_STALE_MS,
  })
}

/** People the user mailed or got mail from, for the recipient fields; idle while `q` is blank. */
export function useContacts(q: string) {
  const workspaceId = useWorkspaceId()
  const query = q.trim()
  return useQuery({
    queryKey: mailKeys.contacts(workspaceId, query),
    queryFn: async () =>
      required((await searchMailContacts({ client: apiClient, path: { workspace_id: workspaceId }, query: { q: query }, throwOnError: true })).data),
    enabled: query !== '',
    placeholderData: keepPreviousData,
    staleTime: LIVE_STALE_MS,
  })
}

/** The signature of each address the user sends as (`null` body when none). */
export function useSignatures(addressIds: readonly string[]) {
  const workspaceId = useWorkspaceId()
  return useQuery({
    queryKey: [...mailKeys.signatures(workspaceId), ...addressIds],
    queryFn: async () =>
      Promise.all(
        addressIds.map(async (addressId) =>
          required((await getMailSignature({ client: apiClient, path: { workspace_id: workspaceId, address_id: addressId }, throwOnError: true })).data),
        ),
      ),
    enabled: addressIds.length > 0,
  })
}

export function useSnippets() {
  const workspaceId = useWorkspaceId()
  return useQuery({
    queryKey: mailKeys.snippets(workspaceId),
    queryFn: async () => required((await listMailSnippets({ client: apiClient, path: { workspace_id: workspaceId }, throwOnError: true })).data),
  })
}

/** The member's own mail settings (the undo time). */
export function useMailSettingsMe() {
  const workspaceId = useWorkspaceId()
  return useQuery({
    queryKey: mailKeys.settingsMe(workspaceId),
    queryFn: async () => required((await getMailSettings({ client: apiClient, path: { workspace_id: workspaceId }, throwOnError: true })).data),
  })
}

export function useVacation(mailboxId: string | null | undefined) {
  const workspaceId = useWorkspaceId()
  return useQuery({
    queryKey: mailKeys.vacation(workspaceId, mailboxId ?? ''),
    queryFn: async () =>
      required((await getMailboxVacation({ client: apiClient, path: { workspace_id: workspaceId, mailbox_id: mailboxId! }, throwOnError: true })).data),
    enabled: Boolean(mailboxId),
  })
}

/** Addresses that bounced or complained, in cursor pages (`data` is the rows of every loaded page). */
export function useSuppressions(q?: string) {
  const workspaceId = useWorkspaceId()
  const query = q?.trim() || undefined
  return useInfiniteQuery({
    queryKey: [...mailKeys.suppressions(workspaceId), query ?? null],
    initialPageParam: undefined as string | undefined,
    queryFn: async ({ pageParam }) =>
      required(
        (await listMailSuppressions({ client: apiClient, path: { workspace_id: workspaceId }, query: { q: query, cursor: pageParam }, throwOnError: true }))
          .data,
      ),
    getNextPageParam: (last: MailSuppressionPage) => last.cursor ?? undefined,
    select: (data) => data.pages.flatMap((page) => page.items),
  })
}

/** The send routes of the root user (`instance`, Admin → Mail) or of the workspace. */
export function useSendRoutes(scope: ProviderScope) {
  const workspaceId = useOptionalWorkspaceId()
  return useQuery({
    queryKey: scope === 'instance' ? queryKeys.adminMailSendRoutes : mailKeys.sendRoutes(workspaceId),
    queryFn: async () =>
      required(
        scope === 'instance'
          ? (await listInstanceMailSendRoutes({ client: apiClient, throwOnError: true })).data
          : (await listWorkspaceMailSendRoutes({ client: apiClient, path: { workspace_id: workspaceId }, throwOnError: true })).data,
      ),
  })
}

/** The workspace's send limits, tier and whether it is paused (owners and admins only). */
export function useSendPolicy(enabled = true) {
  const workspaceId = useWorkspaceId()
  return useQuery({
    enabled,
    queryKey: mailKeys.sendPolicy(workspaceId),
    queryFn: async () => required((await getMailSendPolicy({ client: apiClient, path: { workspace_id: workspaceId }, throwOnError: true })).data),
  })
}

/** Every workspace's tier, use, rates and pause, paused ones first (root user). */
export function useSendPolicies() {
  return useQuery({
    queryKey: queryKeys.adminMailSendPolicies,
    queryFn: async () => required((await listMailSendPolicies({ client: apiClient, throwOnError: true })).data),
  })
}

/** The limits of the New and Standard tiers (root user). */
export function useSendTiers() {
  return useQuery({
    queryKey: queryKeys.adminMailSendTiers,
    queryFn: async () => required((await getMailSendTiers({ client: apiClient, throwOnError: true })).data),
  })
}
