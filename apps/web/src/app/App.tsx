import { ConnectionScreen } from './ConnectionScreen'
import { useEffect } from 'react'
import { ConfirmationModalHost } from '@/components/common/ConfirmationModal'
import { Toaster } from '@/components/ui/sonner'
import { NewVersionNotice } from '@/app/NewVersionNotice'
import { Navigate, Outlet, Route, Routes, useLocation, useNavigate } from 'react-router'
import { setAppNavigate } from '@/lib/navigateBridge'
import { AppShell } from '@/app/shell/AppShell'
import { chatEnabled } from '@/app/shell/productNavigation'
import { ChatPage } from '@/features/chat/pages/ChatPage'
import { ProjectSettingsPage } from '@/features/tasks/pages/ProjectSettingsPage'
import { PullListPage } from '@/features/pulls/pages/PullListPage'
import { PullRedirect } from '@/features/pulls/PullOverlay'
import { TasksPage } from '@/features/tasks/pages/TasksPage'
import { HomePage } from '@/features/home/pages/HomePage'
import { NotFoundPage } from '@/features/not-found/NotFoundPage'
import { TaskTrashPage } from '@/features/tasks/pages/TaskTrashPage'
import { TrashedProjectPage, TrashedTaskPage } from '@/features/tasks/pages/TaskTrashPreviewPage'
import { AsanaImportPage } from '@/features/tasks/pages/AsanaImportPage'
import { LinearImportPage } from '@/features/tasks/pages/LinearImportPage'
import { TrelloImportPage } from '@/features/tasks/pages/TrelloImportPage'
import { DocsPage } from '@/features/docs/pages/DocsPage'
import { DrivePage } from '@/features/drive/pages/DrivePage'
import { AccountLayout, AdminLayout, SettingsLayout } from '@/features/settings/pages/SettingsLayout'
import { AdminAlertsPage } from '@/features/admin/pages/AdminAlertsPage'
import { AdminAuditPage } from '@/features/admin/pages/AdminAuditPage'
import { AdminBackupsPage } from '@/features/admin/pages/AdminBackupsPage'
import { AdminEmailPage } from '@/features/admin/pages/AdminEmailPage'
import { AdminJobsPage } from '@/features/admin/pages/AdminJobsPage'
import { AdminEmailLimitsPage, AdminLimitsPage } from '@/features/admin/pages/AdminLimitsPage'
import { AdminDrivesPage } from '@/features/drive/pages/AdminDrivesPage'
import { AdminStoragePage } from '@/features/admin/pages/AdminStoragePage'
import { AdminSettingsPage } from '@/features/admin/pages/AdminSettingsPage'
import { AdminSignInProvidersPage } from '@/features/admin/pages/AdminSignInProvidersPage'
import { AdminUsersPage } from '@/features/admin/pages/AdminUsersPage'
import { AdminMailPage, AdminMailProvidersPage } from '@/features/admin/pages/AdminMailPage'
import { GeneralPage } from '@/features/settings/pages/GeneralPage'
import { GithubPage } from '@/features/settings/pages/GithubPage'
import { EmojiPage } from '@/features/settings/pages/EmojiPage'
import { DangerZonePage } from '@/features/settings/pages/DangerZonePage'
import { ExportPage } from '@/features/settings/pages/ExportPage'
import { ImportPage } from '@/features/settings/pages/ImportPage'
import { OrbitImportPage } from '@/features/settings/pages/OrbitImportPage'
import { BillingPage } from '@/features/settings/pages/BillingPage'
import { MembersPage } from '@/features/settings/pages/MembersPage'
import { RolesPage } from '@/features/settings/pages/RolesPage'
import { TaskFieldsPage } from '@/features/settings/pages/TaskFieldsPage'
import { SecurityPage } from '@/features/settings/pages/SecurityPage'
import { GithubAccountPage } from '@/features/settings/pages/GithubAccountPage'
import { SessionsPage } from '@/features/settings/pages/SessionsPage'
import { AgenticPage } from '@/features/settings/pages/AgenticPage'
import { ShortcutsPage } from '@/features/settings/pages/ShortcutsPage'
import { StickersPage } from '@/features/settings/pages/StickersPage'
import { BlockedPeoplePage } from '@/features/settings/pages/BlockedPeoplePage'
import { ReportsPage } from '@/features/settings/pages/ReportsPage'
import { StoragePage } from '@/features/settings/pages/StoragePage'
import { NotificationsPage } from '@/features/settings/pages/NotificationsPage'
import { ApiMcpPage } from '@/features/settings/pages/ApiMcpPage'
import { MailDomainsPage } from '@/features/settings/pages/mail/MailDomainsPage'
import { MailProvidersPage } from '@/features/settings/pages/mail/MailProvidersPage'
import { MailMailboxesPage } from '@/features/settings/pages/mail/MailMailboxesPage'
import { MailLabelsPage } from '@/features/settings/pages/mail/MailLabelsPage'
import { FailedMailPage } from '@/features/settings/pages/mail/FailedMailPage'
import { MailSendingPage } from '@/features/settings/pages/mail/MailSendingPage'
import { MailSuppressionsPage } from '@/features/settings/pages/mail/MailSuppressionsPage'
import { MyMailPage } from '@/features/settings/pages/mail/MyMailPage'
import { MailPage } from '@/features/mail/pages/MailPage'
import { WebhooksPage } from '@/features/settings/pages/WebhooksPage'
import { CustomPagesPage } from '@/features/settings/pages/CustomPagesPage'
import { CustomPageView } from '@/features/pages/CustomPageView'
import { MailGate } from '@/features/mail/MailGate'
import { FileStoragePage } from '@/features/settings/pages/FileStoragePage'
import { ProfilePage } from '@/features/profile/pages/ProfilePage'
import { AppearancePage } from '@/features/profile/pages/AppearancePage'
import { InboxPage } from '@/features/inbox/pages/InboxPage'
import { AuthGate, GuestGate } from '@/features/auth/AuthGate'
import { AcceptInvitationPage } from '@/features/auth/pages/AcceptInvitationPage'
import { OAuthConsentPage } from '@/features/auth/pages/OAuthConsentPage'
import { AppSignInPage } from '@/features/auth/pages/AppSignInPage'
import { ProviderCallbackPage } from '@/features/auth/pages/ProviderCallbackPage'
import { LoginPage } from '@/features/auth/pages/LoginPage'
import { RecoveryPage } from '@/features/auth/pages/RecoveryPage'
import { ConfirmEmailPage } from '@/features/auth/pages/ConfirmEmailPage'
import { RegisterPage } from '@/features/auth/pages/RegisterPage'
import { SetupPage } from '@/features/auth/pages/SetupPage'
import { OnboardingPage } from '@/features/onboarding/OnboardingPage'
import { WorkspaceProvider } from '@/features/workspaces/WorkspaceProvider'
import { GuestWorkspaceGate } from '@/features/workspaces/GuestWorkspaceGate'
import { ViewsPage } from '@/features/views/ViewsPage'

/** Hands the router's navigate function to non-component code (markdown links). */
/** A page that has a new address: goes there and keeps the query and the hash. */
function MovedTo({ path }: { path: string }) {
  const { search, hash } = useLocation()
  return <Navigate to={{ pathname: path, search, hash }} replace />
}

function NavigateBridge() {
  const navigate = useNavigate()
  useEffect(() => {
    setAppNavigate((to) => void navigate(to))
  }, [navigate])
  return null
}

export default function App() {
  return (
    <>
      <NavigateBridge />
      <ConfirmationModalHost />
      <Toaster />
      <NewVersionNotice />
      <ConnectionScreen />
      <Routes>
        <Route element={<GuestGate />}>
          <Route path="setup" element={<SetupPage />} />
          <Route path="login" element={<LoginPage />} />
          <Route path="recovery" element={<RecoveryPage />} />
          <Route path="register" element={<RegisterPage />} />
        </Route>
        <Route path="oauth/consent" element={<OAuthConsentPage />} />
        {/* outside GuestGate: connect and confirm come back here signed in */}
        <Route path="login/callback" element={<ProviderCallbackPage />} />
        {/* outside GuestGate: the Orbit app's passkey sign-in asks for the passkey whether or not this browser is signed in */}
        <Route path="login/app" element={<AppSignInPage />} />
        <Route path="accept-invitation" element={<AcceptInvitationPage />} />
        <Route path="confirm-email" element={<ConfirmEmailPage />} />
        <Route element={<AuthGate />}>
          <Route path="onboarding" element={<OnboardingPage />} />
          <Route element={<WorkspaceProvider><Outlet /></WorkspaceProvider>}>
            <Route element={<AppShell />}>
              <Route element={<GuestWorkspaceGate />}>
                <Route index element={<HomePage />} />
                <Route path="tasks" element={<TasksPage />} />
                <Route path="tasks/projects/:projectId/settings/:section?" element={<ProjectSettingsPage />} />
                <Route path="tasks/projects/:projectId/pulls" element={<PullListPage />} />
                <Route path="tasks/pulls/:owner/:repo/:number" element={<PullRedirect />} />
                <Route path="tasks/:taskId" element={<TasksPage />} />
                <Route path="tasks-trash" element={<TaskTrashPage />} />
                <Route path="tasks-trash/task/:taskId" element={<TrashedTaskPage />} />
                <Route path="tasks-trash/project/:projectId" element={<TrashedProjectPage />} />
                <Route path="tasks-import/:importId?" element={<AsanaImportPage />} />
                <Route path="tasks-import/linear/:importId?" element={<LinearImportPage />} />
                <Route path="tasks-import/trello/:importId?" element={<TrelloImportPage />} />
                <Route path="views" element={<ViewsPage />} />
                <Route path="views/:viewId" element={<TasksPage />} />
                <Route path="views/:viewId/:taskId" element={<TasksPage />} />
                <Route path="docs/trash" element={<DocsPage view="trash" />} />
                <Route path="docs/trash/:pageId" element={<DocsPage view="trash" />} />
                <Route path="docs/import/csv" element={<DocsPage view="csv-import" />} />
                <Route path="docs/import/obsidian/:importId?" element={<DocsPage view="obsidian-import" />} />
                <Route path="docs/import/:importId?" element={<DocsPage view="import" />} />
                <Route path="docs/:pageId/form/:viewId" element={<DocsPage view="form" />} />
                <Route path="docs/:pageId?" element={<DocsPage />} />
                <Route path="drive" element={<DrivePage />} />
                <Route path="drive/shared" element={<DrivePage view="shared" />} />
                <Route path="drive/recent" element={<DrivePage view="recent" />} />
                <Route path="drive/starred" element={<DrivePage view="starred" />} />
                <Route path="drive/trash/:driveId?" element={<DrivePage view="trash" />} />
                <Route path="drive/folder/:folderId" element={<DrivePage view="folder" />} />
                <Route path="drive/file/:itemId" element={<DrivePage view="file" />} />
                <Route path="drive/:driveId" element={<DrivePage view="drive" />} />
                <Route path="drive/:driveId/:folderId" element={<DrivePage view="drive" />} />
                <Route path="mail/*" element={<MailGate fallback="/"><MailPage /></MailGate>} />
                {chatEnabled ? (
                  <>
                    <Route path="chat" element={<ChatPage />} />
                    <Route path="chat/unreads" element={<ChatPage />} />
                    <Route path="chat/threads" element={<ChatPage />} />
                    <Route path="chat/:conversationId" element={<ChatPage />} />
                    <Route path="chat/:conversationId/thread/:messageId" element={<ChatPage />} />
                  </>
                ) : (
                  <Route path="chat/*" element={<Navigate to="/tasks" replace />} />
                )}
                <Route path="dm/*" element={<Navigate to={chatEnabled ? '/chat' : '/tasks'} replace />} />
                <Route path="pages/:slug/*" element={<CustomPageView />} />
                <Route path="activity" element={<InboxPage />} />
                <Route path="inbox" element={<MovedTo path="/activity" />} />
                <Route path="profile" element={<AccountLayout />}>
                  <Route index element={<ProfilePage />} />
                  <Route path="general" element={<ProfilePage />} />
                  <Route path="appearance" element={<AppearancePage />} />
                  <Route path="notifications" element={<NotificationsPage />} />
                  <Route path="security" element={<SecurityPage />} />
                  <Route path="github" element={<GithubAccountPage />} />
                  <Route path="sessions" element={<SessionsPage />} />
                  <Route path="blocked" element={<BlockedPeoplePage />} />
                  <Route path="agentic" element={<AgenticPage />} />
                  <Route path="shortcuts" element={<ShortcutsPage />} />
                  <Route path="storage" element={<StoragePage />} />
                </Route>
                <Route path="admin" element={<AdminLayout />}>
                  <Route index element={<AdminSettingsPage />} />
                  <Route path="general" element={<AdminSettingsPage />} />
                  <Route path="alerts" element={<AdminAlertsPage />} />
                  <Route path="users" element={<AdminUsersPage />} />
                  <Route path="email" element={<AdminEmailPage />} />
                  <Route path="sign-in-providers" element={<AdminSignInProvidersPage />} />
                  <Route path="limits">
                    <Route index element={<Navigate to="workspaces" replace />} />
                    <Route path="workspaces" element={<AdminLimitsPage />} />
                    <Route path="email" element={<AdminEmailLimitsPage />} />
                  </Route>
                  <Route path="audit" element={<AdminAuditPage />} />
                  <Route path="storage" element={<AdminStoragePage />} />
                  <Route path="backups" element={<AdminBackupsPage />} />
                  <Route path="jobs" element={<AdminJobsPage />} />
                  <Route path="mail">
                    <Route index element={<Navigate to="server" replace />} />
                    <Route path="server" element={<AdminMailPage />} />
                    <Route path="providers" element={<AdminMailProvidersPage />} />
                  </Route>
                </Route>
                <Route path="settings" element={<SettingsLayout />}>
                  <Route index element={<GeneralPage />} />
                  <Route path="general" element={<GeneralPage />} />
                  {/* labels belong to a project now: each project's settings has them */}
                  <Route path="labels" element={<Navigate to="/tasks" replace />} />
                  <Route path="emoji" element={<EmojiPage />} />
                  <Route path="stickers" element={<StickersPage />} />
                  <Route path="reports" element={<ReportsPage />} />
                  <Route path="github" element={<GithubPage />} />
                  <Route path="api" element={<ApiMcpPage />} />
                  {/* merged into API & MCP; old links and bookmarks still work */}
                  <Route path="agentic" element={<Navigate to="/settings/api" replace />} />
                  <Route path="api-tokens" element={<Navigate to="/settings/api" replace />} />
                  <Route path="billing" element={<BillingPage />} />
                  <Route path="import" element={<ImportPage />} />
                  <Route path="import/orbit/:importId?" element={<OrbitImportPage />} />
                  <Route path="export" element={<ExportPage />} />
                  <Route path="danger-zone" element={<DangerZonePage />} />
                  <Route path="members" element={<MembersPage />} />
                  <Route path="drives" element={<AdminDrivesPage />} />
                  <Route path="roles" element={<RolesPage />} />
                  <Route path="task-fields" element={<TaskFieldsPage />} />
                  <Route path="invitations" element={<Navigate to="/settings/members" replace />} />
                  {/* these moved to the account settings; old links and bookmarks still work */}
                  <Route path="sessions" element={<MovedTo path="/profile/sessions" />} />
                  <Route path="shortcuts" element={<MovedTo path="/profile/shortcuts" />} />
                  <Route path="notifications" element={<MovedTo path="/profile/notifications" />} />
                  <Route element={<MailGate fallback="/settings" />}>
                    <Route path="mail" element={<Navigate to="/settings/mail/domains" replace />} />
                    <Route path="mail/domains" element={<MailDomainsPage />} />
                    <Route path="mail/providers" element={<MailProvidersPage />} />
                    <Route path="mail/mailboxes" element={<MailMailboxesPage />} />
                    <Route path="mail/labels" element={<MailLabelsPage />} />
                    <Route path="mail/failed" element={<FailedMailPage />} />
                    <Route path="mail/sending" element={<MailSendingPage />} />
                    <Route path="mail/suppressions" element={<MailSuppressionsPage />} />
                    <Route path="mail/me" element={<MyMailPage />} />
                  </Route>
                  <Route path="webhooks" element={<WebhooksPage />} />
                  <Route path="custom-pages" element={<CustomPagesPage />} />
                  <Route path="file-storage" element={<FileStoragePage />} />
                </Route>
                <Route path="*" element={<NotFoundPage />} />
              </Route>
            </Route>
          </Route>
        </Route>
      </Routes>
    </>
  )
}
