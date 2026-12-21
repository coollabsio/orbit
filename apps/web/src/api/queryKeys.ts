type TaskFilters = Readonly<Record<string, string | number | boolean | undefined>>

const workspace = (workspaceId: string) => ['workspace', workspaceId] as const

export const queryKeys = {
  assistant: {
    /** Whether the assistant can run in this workspace for the caller. */
    status: (workspaceId: string) => [...workspace(workspaceId), 'assistant', 'status'] as const,
    /** The list; a conversation's own key is apart from it, so refreshing the list leaves open chats alone. */
    conversations: (workspaceId: string) => [...workspace(workspaceId), 'assistant', 'conversation-list'] as const,
    conversation: (workspaceId: string, conversationId: string) => [...workspace(workspaceId), 'assistant', 'conversation', conversationId] as const,
    /** What waits for the member in chat (approvals, held answers); with a chat conversation, its own. */
    chatPrompts: (workspaceId: string, chatConversationId?: string) =>
      chatConversationId ? ([...workspace(workspaceId), 'assistant', 'chat-prompts', chatConversationId] as const) : ([...workspace(workspaceId), 'assistant', 'chat-prompts'] as const),
    /** Workspace settings → AI. */
    settings: (workspaceId: string) => [...workspace(workspaceId), 'assistant', 'settings'] as const,
    /** Workspace settings → AI: this month's messages and tokens per member. */
    usage: (workspaceId: string) => [...workspace(workspaceId), 'assistant', 'usage'] as const,
    /** Admin → AI. */
    instance: ['admin', 'assistant'] as const,
    /** Admin → AI: every workspace's messages this month and its own limit. */
    workspaceLimits: ['admin', 'assistant', 'workspaces'] as const,
    /** The caller's own memories and switches (Account → Assistant). */
    memories: (workspaceId: string) => [...workspace(workspaceId), 'assistant', 'memories'] as const,
    preferences: (workspaceId: string) => [...workspace(workspaceId), 'assistant', 'preferences'] as const,
    /** The caller's automations, and the runs of one. */
    automations: (workspaceId: string) => [...workspace(workspaceId), 'assistant', 'automations'] as const,
    automationRuns: (workspaceId: string, automationId: string) =>
      [...workspace(workspaceId), 'assistant', 'automations', automationId, 'runs'] as const,
  },
  github: {
    /** The signed-in member's GitHub connection in this workspace. */
    connection: (workspaceId: string) => [...workspace(workspaceId), 'github', 'me'] as const,
  },
  setup: ['setup-status'] as const,
  currentUser: ['current-user'] as const,
  /** Orbit Cloud: the caller's trial, which every workspace they create shares. */
  accountTrial: ['account-trial'] as const,
  sessions: ['sessions'] as const,
  /** Whether the authenticator app is on and how many recovery codes are left. */
  twoFactor: ['two-factor'] as const,
  passkeys: ['passkeys'] as const,
  connectedAccounts: ['connected-accounts'] as const,
  shortcuts: ['shortcuts'] as const,
  homeLayout: ['home-layout'] as const,
  /** The browsers the user gets notifications on. */
  pushDevices: ['push-devices'] as const,
  /** Whether this browser is one of them: its push endpoint, or `null`. */
  pushThisDevice: ['push-this-device'] as const,
  notificationPreferences: ['notification-preferences'] as const,
  backups: ['admin', 'backups'] as const,
  adminUsers: ['admin', 'users'] as const,
  adminUserSummary: ['admin', 'user-summary'] as const,
  adminUpdate: ['admin', 'update'] as const,
  /** Open instance problems that need an installation admin (Admin → Alerts). */
  adminAlerts: ['admin', 'alerts'] as const,
  adminSettings: ['admin', 'settings'] as const,
  adminJobLimits: ['admin', 'job-limits'] as const,
  /** The Admin mail page (switch and health card). Workspace mail keys are `mailKeys` in `features/mail/api/keys`. */
  adminMail: ['admin', 'mail'] as const,
  /** The SMTP listener's certificate (ACME). */
  adminMailCertificate: ['admin', 'mail', 'certificate'] as const,
  adminMailProviders: ['admin', 'mail', 'providers'] as const,
  adminMailSendRoutes: ['admin', 'mail', 'send-routes'] as const,
  adminMailSendPolicies: ['admin', 'mail', 'send-policies'] as const,
  adminMailSendTiers: ['admin', 'mail', 'send-tiers'] as const,
  adminMailTest: (testId: string) => ['admin', 'mail', 'test', testId] as const,
  /** Public: what the sign-in pages offer (open registration, email). */
  authOptions: ['auth-options'] as const,
  adminAudit: ['admin', 'audit'] as const,
  workspace,
  workspaces: ['workspaces'] as const,
  members: (workspaceId: string) => [...workspace(workspaceId), 'members'] as const,
  /** What the profile popover shows of one member beside the members list, with the caller's private note. */
  memberProfile: (workspaceId: string, userId: string) => [...workspace(workspaceId), 'profiles', userId] as const,
  /** The caller's separate profile for one workspace (Account → Profile). */
  workspaceProfile: (workspaceId: string) => [...workspace(workspaceId), 'own-profile'] as const,
  invitations: (workspaceId: string) => [...workspace(workspaceId), 'invitations'] as const,
  /** The workspace's custom roles and the permissions they may carry. */
  roles: (workspaceId: string) => [...workspace(workspaceId), 'roles'] as const,
  /** Permissions members hold directly in single projects, such as a project's creator. */
  projectGrants: (workspaceId: string) => [...workspace(workspaceId), 'project-grants'] as const,
  apiTokens: (workspaceId: string) => [...workspace(workspaceId), 'api-tokens'] as const,
  /** Outgoing webhook subscriptions; each one's deliveries sit under it. */
  webhooks: (workspaceId: string) => [...workspace(workspaceId), 'webhooks'] as const,
  webhookDeliveries: (workspaceId: string, webhookId: string) => [...workspace(workspaceId), 'webhooks', webhookId, 'deliveries'] as const,
  /** People from Asana, Linear and Trello imports, mapped to members in Settings → Import. */
  importPeople: (workspaceId: string) => [...workspace(workspaceId), 'import-people'] as const,
  /** Full workspace exports (ZIP archives) that have not expired. */
  workspaceExports: (workspaceId: string) => [...workspace(workspaceId), 'exports'] as const,
  /** Orbit Cloud: the workspace's subscription and access. */
  billing: (workspaceId: string) => [...workspace(workspaceId), 'billing'] as const,
  /** Bytes of files the workspace stores, and its quota. */
  workspaceStorage: (workspaceId: string) => [...workspace(workspaceId), 'storage'] as const,
  /** The workspace's own S3 bucket for its files. */
  workspaceBucket: (workspaceId: string) => [...workspace(workspaceId), 'storage', 'bucket'] as const,
  projects: (workspaceId: string) => [...workspace(workspaceId), 'projects'] as const,
  /** The member's own sidebar order of the projects. */
  projectOrder: (workspaceId: string) => [...workspace(workspaceId), 'project-order'] as const,
  statuses: (workspaceId: string, projectId: string) =>
    [...workspace(workspaceId), 'projects', projectId, 'statuses'] as const,
  projectMembers: (workspaceId: string, projectId: string) =>
    [...workspace(workspaceId), 'projects', projectId, 'members'] as const,
  /** Their task counts change with every task write: refetch them with `tasks.all`. */
  milestones: (workspaceId: string, projectId: string) =>
    [...workspace(workspaceId), 'projects', projectId, 'milestones'] as const,
  cycles: (workspaceId: string, projectId: string) =>
    [...workspace(workspaceId), 'projects', projectId, 'cycles'] as const,
  comments: (workspaceId: string, taskId: string) =>
    [...workspace(workspaceId), 'tasks', 'detail', taskId, 'comments'] as const,
  /** Under the workspace prefix, so the realtime refresh reaches it like comments. */
  timeEntries: (workspaceId: string, taskId: string) =>
    [...workspace(workspaceId), 'tasks', 'detail', taskId, 'time-entries'] as const,
  taskActivity: (workspaceId: string, taskId: string) =>
    [...workspace(workspaceId), 'tasks', 'detail', taskId, 'activity'] as const,
  attachments: (workspaceId: string, taskId: string) =>
    [...workspace(workspaceId), 'tasks', 'detail', taskId, 'attachments'] as const,
  taskRelations: (workspaceId: string, taskId: string) =>
    [...workspace(workspaceId), 'tasks', 'detail', taskId, 'relations'] as const,
  labels: (workspaceId: string) => [...workspace(workspaceId), 'labels'] as const,
  /** The workspace's custom task field gallery. */
  taskFields: (workspaceId: string) => [...workspace(workspaceId), 'task-fields'] as const,
  projectTaskFields: (workspaceId: string, projectId: string) =>
    [...workspace(workspaceId), 'projects', projectId, 'fields'] as const,
  taskFieldValues: (workspaceId: string, taskId: string) =>
    [...workspace(workspaceId), 'tasks', 'detail', taskId, 'fields'] as const,
  commentAttachments: (workspaceId: string, taskId: string, commentId: string) =>
    [...workspace(workspaceId), 'tasks', 'detail', taskId, 'comments', commentId, 'attachments'] as const,
  taskTrash: (workspaceId: string) => [...workspace(workspaceId), 'tasks', 'trash'] as const,
  projectTrash: (workspaceId: string) => [...workspace(workspaceId), 'projects', 'trash'] as const,
  workspaceTrash: (workspaceId: string) => [...workspace(workspaceId), 'trash'] as const,
  audit: (workspaceId: string) => [...workspace(workspaceId), 'audit'] as const,
  notifications: (workspaceId: string, unread?: boolean) =>
    [...workspace(workspaceId), 'notifications', { unread }] as const,
  /** Saved views list; also the prefix of every `view` key (use `exact: true` to target only the list). */
  views: (workspaceId: string) => [...workspace(workspaceId), 'views'] as const,
  view: (workspaceId: string, viewId: string) => [...workspace(workspaceId), 'views', 'detail', viewId] as const,
  viewPreference: (workspaceId: string, pageKey: string) =>
    [...workspace(workspaceId), 'view-preferences', pageKey] as const,
  /** Under `tasks.all`, so every task mutation's existing invalidation and optimistic patch reaches it. */
  taskQuery: (workspaceId: string, body: object) => [...workspace(workspaceId), 'tasks', 'query', body] as const,
  teamspaces: (workspaceId: string) => [...workspace(workspaceId), 'teamspaces'] as const,
  customPages: (workspaceId: string) => [...workspace(workspaceId), 'custom-pages'] as const,
  pages: {
    all: (workspaceId: string) => [...workspace(workspaceId), 'pages'] as const,
    tree: (workspaceId: string) => [...workspace(workspaceId), 'pages', 'tree'] as const,
    detail: (workspaceId: string, pageId: string) => [...workspace(workspaceId), 'pages', 'detail', pageId] as const,
    trash: (workspaceId: string) => [...workspace(workspaceId), 'pages', 'trash'] as const,
    /** A trashed page's read-only preview; not under `trash`, so trash writes do not refetch it. */
    trashed: (workspaceId: string, pageId: string) => [...workspace(workspaceId), 'pages', 'trashed', pageId] as const,
    search: (workspaceId: string, query: string) => [...workspace(workspaceId), 'pages', 'search', query] as const,
    favorites: (workspaceId: string) => [...workspace(workspaceId), 'pages', 'favorites'] as const,
    /** A page's live sub-pages from the server: database rows and their sub-pages are not in the tree. */
    descendants: (workspaceId: string, pageId: string) => [...workspace(workspaceId), 'pages', 'descendants', pageId] as const,
    recent: (workspaceId: string) => [...workspace(workspaceId), 'pages', 'recent'] as const,
    versions: (workspaceId: string, pageId: string) => [...workspace(workspaceId), 'pages', 'versions', pageId] as const,
    threads: (workspaceId: string, pageId: string) => [...workspace(workspaceId), 'pages', 'threads', pageId] as const,
    version: (workspaceId: string, pageId: string, versionId: string) =>
      [...workspace(workspaceId), 'pages', 'versions', pageId, versionId] as const,
  },
  /** A database page's properties and views (`GET /databases/{id}`); its row queries sit under it. Realtime refetches it with the workspace. */
  database: (workspaceId: string, databaseId: string) => [...workspace(workspaceId), 'databases', databaseId] as const,
  /**
   * Deliberately outside the workspace prefix: realtime events invalidate that whole prefix, and an import creates
   * thousands of pages. The import views poll these keys instead of refetching a (large) scan tree on every event.
   */
  notionImports: {
    all: (workspaceId: string) => ['notion-imports', workspaceId] as const,
    list: (workspaceId: string) => ['notion-imports', workspaceId, 'list'] as const,
    detail: (workspaceId: string, importId: string) => ['notion-imports', workspaceId, 'detail', importId] as const,
    tree: (workspaceId: string, importId: string) => ['notion-imports', workspaceId, 'tree', importId] as const,
  },
  /** Outside the workspace prefix for the same reason as `notionImports`. */
  obsidianImports: {
    all: (workspaceId: string) => ['obsidian-imports', workspaceId] as const,
    list: (workspaceId: string) => ['obsidian-imports', workspaceId, 'list'] as const,
    detail: (workspaceId: string, importId: string) => ['obsidian-imports', workspaceId, 'detail', importId] as const,
    tree: (workspaceId: string, importId: string) => ['obsidian-imports', workspaceId, 'tree', importId] as const,
  },
  /** Outside the workspace prefix for the same reason as `notionImports`: an import creates thousands of tasks. */
  asanaImports: {
    all: (workspaceId: string) => ['asana-imports', workspaceId] as const,
    list: (workspaceId: string) => ['asana-imports', workspaceId, 'list'] as const,
    detail: (workspaceId: string, importId: string) => ['asana-imports', workspaceId, 'detail', importId] as const,
    tree: (workspaceId: string, importId: string) => ['asana-imports', workspaceId, 'tree', importId] as const,
  },
  /** Outside the workspace prefix for the same reason as `notionImports`. */
  linearImports: {
    all: (workspaceId: string) => ['linear-imports', workspaceId] as const,
    list: (workspaceId: string) => ['linear-imports', workspaceId, 'list'] as const,
    detail: (workspaceId: string, importId: string) => ['linear-imports', workspaceId, 'detail', importId] as const,
    tree: (workspaceId: string, importId: string) => ['linear-imports', workspaceId, 'tree', importId] as const,
  },
  /** Outside the workspace prefix for the same reason as `notionImports`. */
  orbitImports: {
    list: (workspaceId: string) => ['orbit-imports', workspaceId, 'list'] as const,
    detail: (workspaceId: string, importId: string) => ['orbit-imports', workspaceId, 'detail', importId] as const,
    tree: (workspaceId: string, importId: string) => ['orbit-imports', workspaceId, 'tree', importId] as const,
  },
  /** Outside the workspace prefix for the same reason as `notionImports`. */
  trelloImports: {
    all: (workspaceId: string) => ['trello-imports', workspaceId] as const,
    list: (workspaceId: string) => ['trello-imports', workspaceId, 'list'] as const,
    detail: (workspaceId: string, importId: string) => ['trello-imports', workspaceId, 'detail', importId] as const,
    tree: (workspaceId: string, importId: string) => ['trello-imports', workspaceId, 'tree', importId] as const,
  },
  /**
   * Deliberately outside the workspace prefix: the list changes rarely, and the chat socket says when it does
   * (`emoji.changed`), so a task or page event must not fetch it again.
   */
  customEmoji: (workspaceId: string) => ['custom-emoji', workspaceId] as const,
  /** Outside the workspace prefix for the same reason: the chat socket says when the list changed (`stickers.changed`). */
  customStickers: (workspaceId: string) => ['custom-stickers', workspaceId] as const,
  /**
   * GIFs and stickers from KLIPY for chat, and whether a KLIPY key is set. Outside the workspace prefix: no workspace
   * event changes them. Saving or removing the key in Admin invalidates `all`.
   */
  klipy: {
    all: ['klipy'] as const,
    status: (workspaceId: string) => ['klipy', workspaceId, 'status'] as const,
    search: (workspaceId: string, catalog: string, query: string) => ['klipy', workspaceId, 'search', catalog, query] as const,
  },
  tasks: {
    all: (workspaceId: string) => [...workspace(workspaceId), 'tasks'] as const,
    list: (workspaceId: string, filters: TaskFilters = {}) =>
      [...workspace(workspaceId), 'tasks', 'list', filters] as const,
    detail: (workspaceId: string, taskId: string) =>
      [...workspace(workspaceId), 'tasks', 'detail', taskId] as const,
  },
}
