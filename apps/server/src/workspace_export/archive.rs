//! What a workspace export ZIP holds and how it is written. The layout is in [`README`].
//!
//! Every query reads one table for the whole workspace and groups the rows in memory (text only);
//! file bytes stream from the blob store into the archive, which is written to a file on disk.

use std::collections::{BTreeSet, HashMap};
use std::io::Write;
use std::path::PathBuf;
use std::sync::Mutex;

use orbit_platform::{BlobStore, BlobStoreError, Database, Id, Row, TimestampMillis};
use serde_json::{Map, Value, json};
use tokio::io::AsyncReadExt;
use tokio::sync::mpsc;
use tokio_util::sync::CancellationToken;
use zip::write::SimpleFileOptions;
use zip::{CompressionMethod, ZipWriter};

mod drive;

use super::{ExportError, ExportMode};
use crate::export::names::{
    NameSet, STEM_MAX_CHARS, sanitize_segment, split_file_name, with_extension,
};
use crate::export::{ExportEntry, ExportLimits, compressed_type, plan, zip_time};
use crate::repositories::page_export::{PageExportError, PageExportRepository};
use crate::repositories::tasks::{TaskFieldKind, TaskFieldOption, live_value};

pub(super) const README: &str = "\
Orbit workspace export
======================

All JSON field names are snake_case and stable. Times are RFC 3339 in UTC. Every record has
the \"id\" it has in Orbit, so another Orbit instance can import the archive more than once
without duplicates. People appear as {\"id\", \"name\"}; their email and role are in
workspace.json. Chat and comment text keeps Orbit's mention tokens (<@user-id>,
<#channel-id>, <!channel>, <!here>).

manifest.json
    What the archive is: {\"format\": \"orbit-workspace-export\", \"version\": 1, \"mode\",
    \"orbit_version\", \"exported_at\", \"workspace_id\", \"workspace_name\",
    \"exported_by\": {\"user_id\", \"email\"}}. \"mode\" is \"full\" (the workspace as the
    member who started the export sees it) or \"personal\" (only that member's private pages,
    the private channels and direct messages they are in, their My Drive, and the people who appear in them;
    no tasks, projects, teamspaces or public channels).

workspace.json
    The workspace (id, name, created_at, exported_at, exported_by), its members (id, name,
    email, role, joined_at), teamspaces, projects with their statuses (workflow),
    labels, milestones, cycles and \"fields\" (the ids of the task fields the project shows,
    in its order), \"task_fields\": the workspace's task field gallery, each {\"id\",
    \"name\", \"kind\" (text, number, date, select, multi_select, checkbox, url or
    time_tracking, which has no values: its tasks' time entries are the time),
    \"options\": [{\"id\", \"name\", \"color\"}] (select kinds only), \"created_at\"},
    and custom_pages (the sidebar's web pages: id, slug, name, icon, url, admins_only,
    created_at, updated_at). In a personal export, members are only the people who appear
    in the archive, and there are no projects, task fields or custom pages.

tasks/<KEY>-<number>.json
    One file per task, also tasks in the trash (\"deleted\": true) and tasks of deleted
    projects: title, Markdown description, status, priority, dates, milestone, cycle,
    estimate, creator, assignees, labels, relations, comments, time entries, attachments,
    activity (the task's audit events) and \"field_values\": [{\"field_id\", \"value\"}], where
    value is a string (text, url, YYYY-MM-DD for a date, the option id for select), a number,
    true (checkbox) or a list of option ids (multi_select). A
    comment written with a service account's API token has \"author_service_account\"
    {\"id\", \"name\"} (else null); its \"author\" is the member the write was checked as.
    Each of \"time_entries\" has id, user (who worked), minutes, worked_on (a YYYY-MM-DD
    day), note (Markdown), billable, created_by (who logged it), comment_id (the comment it
    was logged with, else null), created_at and updated_at.

pages/<Teamspace>/<Page>.md, pages/Private/<Page>.md
    Every live page as Markdown, with its sub-pages in the folder <Page>/ next to it and its
    files in <Page>/assets/. Links between exported pages are relative. Private pages are
    only those of the member who started the export.
pages/.../<Page>.blocknote.json
    The same page without loss, next to its .md file: id, parent_id, teamspace_id (null for
    a private page), title, icon, cover_url, position, created_by, created_at, updated_at,
    content (Orbit's BlockNote document) and files. A file link in the content is
    /api/v1/workspaces/<workspace-id>/pages/<page-id>/files/<file-id>; \"files\" lists those
    files with their id, blob_id, name, media_type, size_bytes and path (the file in
    <Page>/assets/, or null when it could not be read from storage).
pages/comments.json
    The comment threads of the exported pages.

chat/<channel>.json, chat/DM - <names>.json
    One file per conversation: its members and messages, each with reactions, files and
    thread replies (\"replies\"). Public channels are all included. Private channels and
    direct messages are included only if the member who started the export is in them.

drive/drives.json
    The drives: id, kind (\"personal\" for a My Drive, else \"shared\"), name, icon, project_id (the linked project,
    if any), owner (the member of a My Drive), created_by, created_at and the members of a shared drive with their
    role (manager, editor, commenter or viewer). A full export holds the member's own My Drive and the shared drives
    the member has a role on, a personal export only the member's My Drive. Another member's My Drive is never in an
    archive.
drive/<drive-id>/items-<n>.json
    The folders and files of a drive, 500 to a file, parents before children: id, parent_id, kind (\"folder\" or
    \"file\"), name, media_type, size_bytes, depth (1 for the top level), created_by, updated_by, created_at,
    updated_at, blob_id, path (the file in files/, or null when it could not be read from storage) and shares (the
    members the item is shared with: user, role, shared_by, created_at). Trashed items and uploads that are not
    finished are not included.

files/<blob-id>/<name>
    The files attached to tasks, comments and chat messages and the files of drives, once per stored blob. The JSON
    files refer to them by \"path\" and \"blob_id\". A file that was deleted from storage
    has \"path\": null.

Not included: trashed pages and trashed Drive items, page version history, notifications, saved views,
Drive stars and recent items, API tokens, integrations, custom emoji and stickers, and other members' private
pages and My Drives.
";

/// What the export reads and as whom.
pub(super) struct Source<'a> {
    pub database: &'a Database,
    pub blobs: &'a dyn BlobStore,
    pub workspace_id: Id,
    pub actor_id: Id,
    pub mode: ExportMode,
    pub origin: &'a str,
    pub now: TimestampMillis,
    pub cancel: &'a CancellationToken,
}

/// Writes the archive to `path` and returns its size in bytes.
pub(super) async fn write(source: &Source<'_>, path: PathBuf) -> Result<u64, ExportError> {
    let zip = ZipSink::create(path, zip_time(source.now));
    let result = contents(source, &zip).await;
    let written = zip.finish().await;
    match (result, written) {
        (Ok(()), Ok(size)) => Ok(size),
        // A closed channel is explained by the writer's own error.
        (Err(ExportError::Storage(_)), Err(error)) | (Ok(()), Err(error)) => Err(io(error)),
        (Err(error), _) => Err(error),
    }
}

fn io(error: std::io::Error) -> ExportError {
    ExportError::Storage(error.to_string())
}

enum Piece {
    Start { path: String, compress: bool },
    Bytes(Vec<u8>),
}

/// The ZIP writer runs on a blocking thread; entries reach it in pieces through a short channel,
/// so a large file never sits in memory.
struct ZipSink {
    sender: mpsc::Sender<Piece>,
    writer: tokio::task::JoinHandle<std::io::Result<u64>>,
}

impl ZipSink {
    fn create(path: PathBuf, modified: zip::DateTime) -> Self {
        let (sender, mut receiver) = mpsc::channel::<Piece>(8);
        let writer = tokio::task::spawn_blocking(move || -> std::io::Result<u64> {
            let file = std::fs::File::create(&path)?;
            let mut zip = ZipWriter::new(std::io::BufWriter::new(file));
            while let Some(piece) = receiver.blocking_recv() {
                match piece {
                    Piece::Start { path, compress } => {
                        let method = if compress {
                            CompressionMethod::Deflated
                        } else {
                            CompressionMethod::Stored
                        };
                        let options = SimpleFileOptions::default()
                            .compression_method(method)
                            .last_modified_time(modified)
                            .unix_permissions(0o644)
                            .large_file(true);
                        zip.start_file(path, options)
                            .map_err(std::io::Error::other)?;
                    }
                    Piece::Bytes(bytes) => zip.write_all(&bytes)?,
                }
            }
            let file = zip
                .finish()
                .map_err(std::io::Error::other)?
                .into_inner()
                .map_err(std::io::IntoInnerError::into_error)?;
            file.sync_all()?;
            Ok(file.metadata()?.len())
        });
        Self { sender, writer }
    }

    async fn send(&self, piece: Piece) -> Result<(), ExportError> {
        self.sender
            .send(piece)
            .await
            .map_err(|_| ExportError::Storage("the archive writer stopped".to_owned()))
    }

    async fn file(&self, path: String, bytes: Vec<u8>) -> Result<(), ExportError> {
        self.send(Piece::Start {
            path,
            compress: true,
        })
        .await?;
        self.send(Piece::Bytes(bytes)).await
    }

    async fn json(&self, path: String, value: &Value) -> Result<(), ExportError> {
        let bytes = serde_json::to_vec_pretty(value).map_err(|error| io(error.into()))?;
        self.file(path, bytes).await
    }

    /// Streams a stored blob into the entry `path`. `false` when the blob is not in storage.
    async fn blob(
        &self,
        blobs: &dyn BlobStore,
        cancel: &CancellationToken,
        path: String,
        storage_key: &str,
        compress: bool,
    ) -> Result<bool, ExportError> {
        let mut reader = match blobs.open(storage_key).await {
            Ok(reader) => reader,
            Err(BlobStoreError::Io { source, .. })
                if source.kind() == std::io::ErrorKind::NotFound =>
            {
                return Ok(false);
            }
            Err(error) => return Err(ExportError::Storage(error.to_string())),
        };
        self.send(Piece::Start { path, compress }).await?;
        loop {
            if cancel.is_cancelled() {
                return Err(ExportError::Cancelled);
            }
            let mut buffer = vec![0_u8; 256 * 1024];
            let count = reader.read(&mut buffer).await.map_err(io)?;
            if count == 0 {
                return Ok(true);
            }
            buffer.truncate(count);
            self.send(Piece::Bytes(buffer)).await?;
        }
    }

    async fn finish(self) -> std::io::Result<u64> {
        drop(self.sender);
        self.writer.await.map_err(std::io::Error::other)?
    }
}

/// The files of tasks, comments and chat messages, each blob once under `files/`.
#[derive(Default)]
struct Files {
    paths: HashMap<String, String>,
    /// `(path, storage_key, compress)` in the order they were first referenced.
    order: Vec<(String, String, bool)>,
}

impl Files {
    /// The archive path of the blob, `None` for a deleted file.
    fn add(&mut self, row: &sqlx::any::AnyRow, name: &str, media_type: &str) -> Value {
        if row.get::<Option<i64>, _>("blob_deleted_at").is_some() {
            return Value::Null;
        }
        let blob_id: String = row.get("blob_id");
        if let Some(path) = self.paths.get(&blob_id) {
            return json!(path);
        }
        let (stem, extension) = split_file_name(name);
        let path = format!("files/{blob_id}/{}", with_extension(&stem, &extension));
        self.paths.insert(blob_id, path.clone());
        self.order.push((
            path.clone(),
            row.get("storage_key"),
            !compressed_type(media_type),
        ));
        json!(path)
    }
}

fn time(millis: i64) -> Value {
    json!(TimestampMillis::from_millis(millis))
}

fn optional_time(millis: Option<i64>) -> Value {
    millis.map_or(Value::Null, time)
}

/// `{"id", "name"}` of a user id. It remembers who it named, for the members of a personal
/// export.
struct People {
    names: HashMap<String, String>,
    named: Mutex<BTreeSet<String>>,
}

impl People {
    fn of(&self, id: Option<String>) -> Value {
        match id {
            Some(id) => {
                let person = json!({"name": self.names.get(&id), "id": id});
                self.named
                    .lock()
                    .unwrap_or_else(std::sync::PoisonError::into_inner)
                    .insert(id);
                person
            }
            None => Value::Null,
        }
    }

    /// Remembers the members that the `<@user-id>` tokens in `text` mention.
    fn mentioned_in(&self, text: &str) {
        let mut named = self
            .named
            .lock()
            .unwrap_or_else(std::sync::PoisonError::into_inner);
        for token in text.split("<@").skip(1) {
            if let Some((id, _)) = token.split_once('>')
                && self.names.contains_key(id)
            {
                named.insert(id.to_owned());
            }
        }
    }
}

fn push(map: &mut HashMap<String, Vec<Value>>, key: String, value: Value) {
    map.entry(key).or_default().push(value);
}

async fn contents(source: &Source<'_>, zip: &ZipSink) -> Result<(), ExportError> {
    let pool = source.database.pool();
    let workspace = source.workspace_id.to_string();
    let people = People {
        names: sqlx::query(
            "SELECT id, display_name FROM users WHERE id IN ( \
             SELECT user_id FROM memberships WHERE workspace_id = $1 \
             UNION SELECT creator_id FROM tasks WHERE workspace_id = $1 \
             UNION SELECT author_id FROM task_comments WHERE workspace_id = $1 \
             UNION SELECT user_id FROM task_time_entries WHERE workspace_id = $1 \
             UNION SELECT created_by FROM task_time_entries WHERE workspace_id = $1 \
             UNION SELECT author_id FROM page_comments WHERE workspace_id = $1 \
             UNION SELECT chat_messages.author_id FROM chat_messages JOIN chat_conversations \
             ON chat_conversations.id = chat_messages.conversation_id \
             WHERE chat_conversations.workspace_id = $1)",
        )
        .bind(&workspace)
        .fetch_all(pool)
        .await?
        .into_iter()
        .map(|row| (row.get("id"), row.get("display_name")))
        .collect(),
        named: Mutex::default(),
    };
    let mut files = Files::default();
    if source.mode == ExportMode::Full {
        tasks(source, zip, &people, &mut files).await?;
    }
    pages(source, zip, &people).await?;
    chat(source, zip, &people, &mut files).await?;
    drive::drives(source, zip, &people, &mut files).await?;
    // Last, so a personal export lists only the people that its content named.
    workspace_json(source, zip, &people).await?;

    let mut missing = Vec::new();
    for (path, storage_key, compress) in files.order {
        if !zip
            .blob(
                source.blobs,
                source.cancel,
                path.clone(),
                &storage_key,
                compress,
            )
            .await?
        {
            missing.push(path);
        }
    }
    let mut readme = README.to_owned();
    if !missing.is_empty() {
        tracing::warn!(count = missing.len(), workspace_id = %workspace, "export: files missing from storage");
        readme.push_str("\nFiles that could not be read from storage (not in this archive):\n");
        for path in missing {
            readme.push_str(&format!("    {path}\n"));
        }
    }
    zip.file("README.txt".to_owned(), readme.into_bytes()).await
}

async fn workspace_json(
    source: &Source<'_>,
    zip: &ZipSink,
    people: &People,
) -> Result<(), ExportError> {
    let pool = source.database.pool();
    let workspace = source.workspace_id.to_string();
    let row = sqlx::query("SELECT name, created_at FROM workspaces WHERE id = $1")
        .bind(&workspace)
        .fetch_one(pool)
        .await?;
    let name: String = row.get("name");
    let exported_by = people.of(Some(source.actor_id.to_string()));
    let email: Option<String> = sqlx::query_scalar("SELECT email FROM users WHERE id = $1")
        .bind(source.actor_id.to_string())
        .fetch_optional(pool)
        .await?;
    zip.json(
        "manifest.json".to_owned(),
        &json!({
            "format": "orbit-workspace-export",
            "version": 1,
            "mode": source.mode,
            "orbit_version": env!("CARGO_PKG_VERSION"),
            "exported_at": json!(source.now),
            "workspace_id": workspace,
            "workspace_name": name,
            "exported_by": {"user_id": source.actor_id.to_string(), "email": email},
        }),
    )
    .await?;
    let personal = source.mode == ExportMode::Personal;
    let named = people
        .named
        .lock()
        .unwrap_or_else(std::sync::PoisonError::into_inner)
        .clone();
    let members: Vec<Value> = sqlx::query(
        "SELECT users.id, users.display_name, users.email, memberships.role, memberships.created_at \
         FROM memberships JOIN users ON users.id = memberships.user_id \
         WHERE memberships.workspace_id = $1 ORDER BY memberships.created_at, users.id",
    )
    .bind(&workspace)
    .fetch_all(pool)
    .await?
    .into_iter()
    .filter(|row| !personal || named.contains(&row.get::<String, _>("id")))
    .map(|row| {
        json!({
            "id": row.get::<String, _>("id"),
            "name": row.get::<String, _>("display_name"),
            "email": row.get::<String, _>("email"),
            "role": row.get::<String, _>("role"),
            "joined_at": time(row.get("created_at")),
        })
    })
    .collect();
    let (teamspaces, projects, task_fields) = if personal {
        (Vec::new(), Vec::new(), Vec::new())
    } else {
        structure(source).await?
    };
    let custom_pages = if personal {
        Vec::new()
    } else {
        custom_pages(source).await?
    };
    zip.json(
        "workspace.json".to_owned(),
        &json!({
            "id": workspace,
            "name": name,
            "created_at": time(row.get("created_at")),
            "exported_at": json!(source.now),
            "exported_by": exported_by,
            "members": members,
            "teamspaces": teamspaces,
            "projects": projects,
            "task_fields": task_fields,
            "custom_pages": custom_pages,
        }),
    )
    .await
}

/// The custom pages of the sidebar (a full export is only for owners and admins, who see them all).
async fn custom_pages(source: &Source<'_>) -> Result<Vec<Value>, ExportError> {
    Ok(sqlx::query(
        "SELECT id, slug, name, icon, url, admins_only, created_at, updated_at FROM custom_pages \
         WHERE workspace_id = $1 ORDER BY lower(name), id",
    )
    .bind(source.workspace_id.to_string())
    .fetch_all(source.database.pool())
    .await?
    .into_iter()
    .map(|row| {
        json!({
            "id": row.get::<String, _>("id"),
            "slug": row.get::<String, _>("slug"),
            "name": row.get::<String, _>("name"),
            "icon": row.get::<Option<String>, _>("icon"),
            "url": row.get::<String, _>("url"),
            "admins_only": row.get::<bool, _>("admins_only"),
            "created_at": time(row.get("created_at")),
            "updated_at": time(row.get("updated_at")),
        })
    })
    .collect())
}

/// The teamspaces, the projects with their statuses, labels, milestones, cycles and fields, and
/// the workspace's task field gallery.
async fn structure(
    source: &Source<'_>,
) -> Result<(Vec<Value>, Vec<Value>, Vec<Value>), ExportError> {
    let pool = source.database.pool();
    let workspace = source.workspace_id.to_string();
    let teamspaces: Vec<Value> = sqlx::query(
        "SELECT id, name, icon, created_at FROM teamspaces WHERE workspace_id = $1 \
         ORDER BY position, id",
    )
    .bind(&workspace)
    .fetch_all(pool)
    .await?
    .into_iter()
    .map(|row| {
        json!({
            "id": row.get::<String, _>("id"),
            "name": row.get::<String, _>("name"),
            "icon": row.get::<Option<String>, _>("icon"),
            "created_at": time(row.get("created_at")),
        })
    })
    .collect();
    let mut statuses = HashMap::new();
    for row in sqlx::query(
        "SELECT id, project_id, name, description, color, category FROM task_statuses \
         WHERE workspace_id = $1 ORDER BY position, id",
    )
    .bind(&workspace)
    .fetch_all(pool)
    .await?
    {
        push(
            &mut statuses,
            row.get("project_id"),
            json!({
                "id": row.get::<String, _>("id"),
                "name": row.get::<String, _>("name"),
                "description": row.get::<String, _>("description"),
                "color": row.get::<String, _>("color"),
                "category": row.get::<String, _>("category"),
            }),
        );
    }
    let mut labels = HashMap::new();
    for row in sqlx::query(
        "SELECT id, project_id, name, color FROM labels WHERE workspace_id = $1 ORDER BY name, id",
    )
    .bind(&workspace)
    .fetch_all(pool)
    .await?
    {
        push(
            &mut labels,
            row.get("project_id"),
            json!({
                "id": row.get::<String, _>("id"),
                "name": row.get::<String, _>("name"),
                "color": row.get::<String, _>("color"),
            }),
        );
    }
    let mut milestones = HashMap::new();
    for row in sqlx::query(
        "SELECT id, project_id, name, description, target_at FROM task_milestones \
         WHERE workspace_id = $1 ORDER BY position, id",
    )
    .bind(&workspace)
    .fetch_all(pool)
    .await?
    {
        push(
            &mut milestones,
            row.get("project_id"),
            json!({
                "id": row.get::<String, _>("id"),
                "name": row.get::<String, _>("name"),
                "description": row.get::<Option<String>, _>("description"),
                "target_at": optional_time(row.get("target_at")),
            }),
        );
    }
    let mut cycles = HashMap::new();
    for row in sqlx::query(
        "SELECT id, project_id, number, name, starts_at, ends_at FROM task_cycles \
         WHERE workspace_id = $1 ORDER BY starts_at, id",
    )
    .bind(&workspace)
    .fetch_all(pool)
    .await?
    {
        push(
            &mut cycles,
            row.get("project_id"),
            json!({
                "id": row.get::<String, _>("id"),
                "number": row.get::<i64, _>("number"),
                "name": row.get::<Option<String>, _>("name"),
                "starts_at": time(row.get("starts_at")),
                "ends_at": time(row.get("ends_at")),
            }),
        );
    }
    let task_fields: Vec<Value> = sqlx::query(
        "SELECT id, name, kind, options_json, created_at FROM task_fields WHERE workspace_id = $1 \
         ORDER BY lower(name), id",
    )
    .bind(&workspace)
    .fetch_all(pool)
    .await?
    .into_iter()
    .map(|row| {
        let options: Value =
            serde_json::from_str(row.get::<&str, _>("options_json")).unwrap_or_else(|_| json!([]));
        json!({
            "id": row.get::<String, _>("id"),
            "name": row.get::<String, _>("name"),
            "kind": row.get::<String, _>("kind"),
            "options": options,
            "created_at": time(row.get("created_at")),
        })
    })
    .collect();
    let mut project_fields: HashMap<String, Vec<Value>> = HashMap::new();
    for row in sqlx::query(
        "SELECT project_task_fields.project_id, project_task_fields.field_id FROM project_task_fields \
         JOIN task_fields ON task_fields.id = project_task_fields.field_id \
         WHERE task_fields.workspace_id = $1 \
         ORDER BY project_task_fields.position, project_task_fields.field_id",
    )
    .bind(&workspace)
    .fetch_all(pool)
    .await?
    {
        push(
            &mut project_fields,
            row.get("project_id"),
            json!(row.get::<String, _>("field_id")),
        );
    }
    let projects: Vec<Value> = sqlx::query(
        "SELECT id, name, project_key, color, deleted_at, created_at FROM projects \
         WHERE workspace_id = $1 ORDER BY created_at, id",
    )
    .bind(&workspace)
    .fetch_all(pool)
    .await?
    .into_iter()
    .map(|row| {
        let id: String = row.get("id");
        json!({
            "key": row.get::<String, _>("project_key"),
            "name": row.get::<String, _>("name"),
            "color": row.get::<String, _>("color"),
            "deleted": row.get::<Option<i64>, _>("deleted_at").is_some(),
            "created_at": time(row.get("created_at")),
            "statuses": statuses.remove(&id).unwrap_or_default(),
            "labels": labels.remove(&id).unwrap_or_default(),
            "milestones": milestones.remove(&id).unwrap_or_default(),
            "cycles": cycles.remove(&id).unwrap_or_default(),
            "fields": project_fields.remove(&id).unwrap_or_default(),
            "id": id,
        })
    })
    .collect();
    Ok((teamspaces, projects, task_fields))
}

async fn tasks(
    source: &Source<'_>,
    zip: &ZipSink,
    people: &People,
    files: &mut Files,
) -> Result<(), ExportError> {
    let pool = source.database.pool();
    let workspace = source.workspace_id.to_string();
    let fetch = |sql: &'static str| sqlx::query(sql).bind(workspace.clone()).fetch_all(pool);

    let mut assignees = HashMap::new();
    for row in fetch(
        "SELECT task_assignees.task_id, task_assignees.user_id FROM task_assignees \
         JOIN tasks ON tasks.id = task_assignees.task_id WHERE tasks.workspace_id = $1 \
         ORDER BY task_assignees.user_id",
    )
    .await?
    {
        push(
            &mut assignees,
            row.get("task_id"),
            people.of(row.get("user_id")),
        );
    }
    let mut labels = HashMap::new();
    for row in fetch(
        "SELECT task_labels.task_id, labels.id, labels.name FROM task_labels \
         JOIN labels ON labels.id = task_labels.label_id WHERE labels.workspace_id = $1 \
         ORDER BY labels.name, labels.id",
    )
    .await?
    {
        push(
            &mut labels,
            row.get("task_id"),
            json!({"id": row.get::<String, _>("id"), "name": row.get::<String, _>("name")}),
        );
    }
    let mut relations = HashMap::new();
    for row in fetch(
        "SELECT task_id, related_task_id, type FROM task_relations WHERE workspace_id = $1 \
         ORDER BY created_at, id",
    )
    .await?
    {
        let (from, to): (String, String) = (row.get("task_id"), row.get("related_task_id"));
        let relation =
            json!({"type": row.get::<String, _>("type"), "task_id": from, "related_task_id": to});
        push(&mut relations, from, relation.clone());
        push(&mut relations, to, relation);
    }
    // Attachments of a task (`comment_id` NULL) and of its comments.
    let mut task_files = HashMap::new();
    let mut comment_files = HashMap::new();
    for row in fetch(
        "SELECT attachment_references.id, attachment_references.task_id, attachment_references.comment_id, \
         attachment_references.display_name, attachment_references.media_type, attachment_references.inline, \
         attachment_references.created_at, attachment_blobs.id AS blob_id, attachment_blobs.byte_size, \
         attachment_blobs.storage_key, attachment_blobs.deleted_at AS blob_deleted_at \
         FROM attachment_references JOIN attachment_blobs ON attachment_blobs.id = attachment_references.blob_id \
         WHERE attachment_references.workspace_id = $1 \
         ORDER BY attachment_references.created_at, attachment_references.id",
    )
    .await?
    {
        let name: String = row.get("display_name");
        let media_type: String = row.get("media_type");
        let attachment = json!({
            "id": row.get::<String, _>("id"),
            "blob_id": row.get::<String, _>("blob_id"),
            "name": name,
            "media_type": media_type,
            "size_bytes": row.get::<i64, _>("byte_size"),
            "inline": row.get::<bool, _>("inline"),
            "created_at": time(row.get("created_at")),
            "path": files.add(&row, &name, &media_type),
        });
        match row.get::<Option<String>, _>("comment_id") {
            Some(comment) => push(&mut comment_files, comment, attachment),
            None => push(&mut task_files, row.get("task_id"), attachment),
        }
    }
    let mut comments = HashMap::new();
    for row in fetch(
        "SELECT task_comments.id, task_comments.task_id, task_comments.parent_id, \
         task_comments.author_id, task_comments.author_service_account_id, \
         service_accounts.name AS author_service_account_name, task_comments.body, \
         task_comments.created_at, task_comments.updated_at FROM task_comments \
         LEFT JOIN service_accounts ON service_accounts.id = task_comments.author_service_account_id \
         WHERE task_comments.workspace_id = $1 ORDER BY task_comments.created_at, task_comments.id",
    )
    .await?
    {
        let id: String = row.get("id");
        let service_account = row
            .get::<Option<String>, _>("author_service_account_id")
            .map(|account| {
                json!({"id": account, "name": row.get::<Option<String>, _>("author_service_account_name")})
            });
        push(
            &mut comments,
            row.get("task_id"),
            json!({
                "parent_id": row.get::<Option<String>, _>("parent_id"),
                "author": people.of(row.get("author_id")),
                "author_service_account": service_account,
                "body": row.get::<String, _>("body"),
                "created_at": time(row.get("created_at")),
                "updated_at": time(row.get("updated_at")),
                "attachments": comment_files.remove(&id).unwrap_or_default(),
                "id": id,
            }),
        );
    }
    let mut time_entries = HashMap::new();
    for row in fetch(
        "SELECT id, task_id, user_id, minutes, worked_on, note, billable, created_by, comment_id, created_at, updated_at \
         FROM task_time_entries WHERE workspace_id = $1 ORDER BY worked_on, created_at, id",
    )
    .await?
    {
        push(
            &mut time_entries,
            row.get("task_id"),
            json!({
                "id": row.get::<String, _>("id"),
                "user": people.of(row.get("user_id")),
                "minutes": row.get::<i64, _>("minutes"),
                "worked_on": row.get::<String, _>("worked_on"),
                "note": row.get::<String, _>("note"),
                "billable": row.get::<i64, _>("billable") != 0,
                "created_by": people.of(row.get("created_by")),
                "comment_id": row.get::<Option<String>, _>("comment_id"),
                "created_at": time(row.get("created_at")),
                "updated_at": time(row.get("updated_at")),
            }),
        );
    }
    let mut activity = HashMap::new();
    for row in fetch(
        "SELECT resource_id, action, actor_id, metadata_json, occurred_at FROM audit_events \
         WHERE workspace_id = $1 AND resource_type = 'task' AND resource_id IS NOT NULL \
         ORDER BY occurred_at, id",
    )
    .await?
    {
        let metadata: Value =
            serde_json::from_str(row.get::<&str, _>("metadata_json")).unwrap_or(Value::Null);
        push(
            &mut activity,
            row.get("resource_id"),
            json!({
                "action": row.get::<String, _>("action"),
                "actor": people.of(row.get("actor_id")),
                "occurred_at": time(row.get("occurred_at")),
                "metadata": metadata,
            }),
        );
    }

    let field_specs: HashMap<String, (TaskFieldKind, Vec<TaskFieldOption>)> =
        fetch("SELECT id, kind, options_json FROM task_fields WHERE workspace_id = $1")
            .await?
            .into_iter()
            .filter_map(|row| {
                let kind = serde_json::from_value(json!(row.get::<&str, _>("kind"))).ok()?;
                let options = serde_json::from_str(row.get::<&str, _>("options_json")).ok()?;
                Some((row.get("id"), (kind, options)))
            })
            .collect();
    let mut field_values = HashMap::new();
    for row in fetch(
        "SELECT task_field_values.task_id, task_field_values.field_id, task_field_values.value_json \
         FROM task_field_values JOIN tasks ON tasks.id = task_field_values.task_id \
         WHERE tasks.workspace_id = $1 ORDER BY task_field_values.field_id",
    )
    .await?
    {
        let field_id: String = row.get("field_id");
        let Some((kind, options)) = field_specs.get(&field_id) else {
            continue;
        };
        let Ok(value) = serde_json::from_str::<Value>(row.get::<&str, _>("value_json")) else {
            continue;
        };
        // As the app reads it: options removed from the field are left out.
        if let Some(value) = live_value(*kind, options, value) {
            push(
                &mut field_values,
                row.get("task_id"),
                json!({"field_id": field_id, "value": value}),
            );
        }
    }

    let mut names = NameSet::default();
    for row in fetch(
        "SELECT tasks.id, tasks.number, projects.project_key, tasks.project_id, tasks.status_id, \
         task_statuses.name AS status_name, tasks.title, tasks.description, tasks.priority, \
         tasks.parent_task_id, tasks.creator_id, tasks.source_url, tasks.due_start_at, tasks.due_at, \
         tasks.completed_at, tasks.deleted_at, tasks.created_at, tasks.updated_at, \
         tasks.milestone_id, task_milestones.name AS milestone_name, tasks.cycle_id, \
         task_cycles.number AS cycle_number, tasks.estimate \
         FROM tasks JOIN projects ON projects.id = tasks.project_id \
         LEFT JOIN task_statuses ON task_statuses.id = tasks.status_id \
         LEFT JOIN task_milestones ON task_milestones.id = tasks.milestone_id \
         LEFT JOIN task_cycles ON task_cycles.id = tasks.cycle_id \
         WHERE tasks.workspace_id = $1 ORDER BY projects.project_key, tasks.number, tasks.id",
    )
    .await?
    {
        if source.cancel.is_cancelled() {
            return Err(ExportError::Cancelled);
        }
        let id: String = row.get("id");
        let key = match row.get::<Option<i64>, _>("number") {
            Some(number) => format!("{}-{number}", row.get::<String, _>("project_key")),
            None => id.clone(),
        };
        let file = names.claim(&sanitize_segment(&key, STEM_MAX_CHARS, "task"), &["json"]);
        let task = json!({
            "id": id,
            "key": key,
            "project_id": row.get::<String, _>("project_id"),
            "status": {
                "id": row.get::<String, _>("status_id"),
                "name": row.get::<Option<String>, _>("status_name"),
            },
            "title": row.get::<String, _>("title"),
            "description": row.get::<String, _>("description"),
            "priority": row.get::<String, _>("priority"),
            "parent_task_id": row.get::<Option<String>, _>("parent_task_id"),
            "creator": people.of(row.get("creator_id")),
            "source_url": row.get::<Option<String>, _>("source_url"),
            "due_start_at": optional_time(row.get("due_start_at")),
            "due_at": optional_time(row.get("due_at")),
            "milestone": row.get::<Option<String>, _>("milestone_id").map(|id| {
                json!({"id": id, "name": row.get::<Option<String>, _>("milestone_name")})
            }),
            "cycle": row.get::<Option<String>, _>("cycle_id").map(|id| {
                json!({"id": id, "number": row.get::<Option<i64>, _>("cycle_number")})
            }),
            "estimate": row.get::<Option<i64>, _>("estimate"),
            "completed_at": optional_time(row.get("completed_at")),
            "deleted": row.get::<Option<i64>, _>("deleted_at").is_some(),
            "deleted_at": optional_time(row.get("deleted_at")),
            "created_at": time(row.get("created_at")),
            "updated_at": time(row.get("updated_at")),
            "assignees": assignees.remove(&id).unwrap_or_default(),
            "labels": labels.remove(&id).unwrap_or_default(),
            "relations": relations.remove(&id).unwrap_or_default(),
            "attachments": task_files.remove(&id).unwrap_or_default(),
            "comments": comments.remove(&id).unwrap_or_default(),
            "time_entries": time_entries.remove(&id).unwrap_or_default(),
            "activity": activity.remove(&id).unwrap_or_default(),
            "field_values": field_values.remove(&id).unwrap_or_default(),
        });
        zip.json(format!("tasks/{file}.json"), &task).await?;
    }
    Ok(())
}

fn page_error(error: PageExportError) -> ExportError {
    match error {
        PageExportError::Unavailable(error) => ExportError::Unavailable(error),
        PageExportError::NotFound => ExportError::NotFound,
        error => ExportError::Storage(error.to_string()),
    }
}

async fn pages(source: &Source<'_>, zip: &ZipSink, people: &People) -> Result<(), ExportError> {
    let pages = PageExportRepository::new(source.database.clone())
        .load_workspace(
            source.workspace_id,
            source.actor_id,
            "pages",
            source.mode == ExportMode::Personal,
        )
        .await
        .map_err(page_error)?;
    if pages.pages.is_empty() {
        return Ok(());
    }
    let unlimited = ExportLimits {
        max_pages: usize::MAX,
        max_bytes: u64::MAX,
    };
    let plan = plan(
        &pages,
        source.workspace_id,
        source.origin,
        source.now,
        unlimited,
    )
    .map_err(page_error)?;
    // The plan lists the Markdown files first, in the order of `pages.pages`.
    let paths: HashMap<String, (String, String)> = pages
        .pages
        .iter()
        .zip(&plan.entries)
        .map(|(page, entry)| {
            (
                page.id.to_string(),
                (entry.path().to_owned(), page.title.clone()),
            )
        })
        .collect();
    let mut page_files: HashMap<Id, Vec<Value>> = HashMap::new();
    for entry in plan.entries {
        match entry {
            ExportEntry::Markdown { path, text } => zip.file(path, text.into_bytes()).await?,
            ExportEntry::Asset {
                path,
                page_id,
                file_id,
                compress,
                ..
            } => {
                let file = &pages.files[&(page_id, file_id)];
                let stored = zip
                    .blob(
                        source.blobs,
                        source.cancel,
                        path.clone(),
                        &file.storage_key,
                        compress,
                    )
                    .await?;
                page_files.entry(page_id).or_default().push(json!({
                    "id": file.id.to_string(),
                    "blob_id": file.blob_id.to_string(),
                    "name": file.file_name,
                    "media_type": file.mime_type,
                    "size_bytes": file.size_bytes,
                    "path": stored.then_some(path),
                }));
            }
        }
    }

    let pool = source.database.pool();
    let workspace = source.workspace_id.to_string();
    let mut details = HashMap::new();
    for row in sqlx::query(
        "SELECT id, teamspace_id, position, creator_id, created_at, updated_at FROM pages \
         WHERE workspace_id = $1 AND deleted_at IS NULL",
    )
    .bind(&workspace)
    .fetch_all(pool)
    .await?
    {
        details.insert(row.get::<String, _>("id"), row);
    }
    for page in &pages.pages {
        let id = page.id.to_string();
        let (Some((path, _)), Some(row)) = (paths.get(&id), details.get(&id)) else {
            continue;
        };
        let stem = path.strip_suffix(".md").unwrap_or(path);
        zip.json(
            format!("{stem}.blocknote.json"),
            &json!({
                "id": id,
                "parent_id": page.parent_id.map(|parent| parent.to_string()),
                "teamspace_id": row.get::<Option<String>, _>("teamspace_id"),
                "title": page.title,
                "icon": page.icon,
                "cover_url": page.cover_url,
                "position": row.get::<i64, _>("position"),
                "created_by": people.of(row.get("creator_id")),
                "created_at": time(row.get("created_at")),
                "updated_at": time(row.get("updated_at")),
                "content": page.content,
                "files": page_files.remove(&page.id).unwrap_or_default(),
            }),
        )
        .await?;
    }

    // Threads first, so only the comments of exported pages name their authors.
    let mut threads: HashMap<String, Vec<(String, Value)>> = HashMap::new();
    let mut order = Vec::new();
    for row in sqlx::query(
        "SELECT id, page_id, created_by, quote, resolved_at, resolved_by, created_at \
         FROM page_threads WHERE workspace_id = $1 ORDER BY created_at, id",
    )
    .bind(&workspace)
    .fetch_all(pool)
    .await?
    {
        let page_id: String = row.get("page_id");
        if !paths.contains_key(&page_id) {
            continue;
        }
        let id: String = row.get("id");
        if !threads.contains_key(&page_id) {
            order.push(page_id.clone());
        }
        threads.entry(page_id).or_default().push((
            id.clone(),
            json!({
                "quote": row.get::<Option<String>, _>("quote"),
                "created_by": people.of(row.get("created_by")),
                "created_at": time(row.get("created_at")),
                "resolved_at": optional_time(row.get("resolved_at")),
                "resolved_by": people.of(row.get("resolved_by")),
                "id": id,
            }),
        ));
    }
    if order.is_empty() {
        return Ok(());
    }
    let exported: std::collections::HashSet<&str> = threads
        .values()
        .flatten()
        .map(|(id, _)| id.as_str())
        .collect();
    let mut comments = HashMap::new();
    for row in sqlx::query(
        "SELECT id, thread_id, author_id, body_text, created_at, edited_at, deleted_at \
         FROM page_comments WHERE workspace_id = $1 ORDER BY created_at, id",
    )
    .bind(&workspace)
    .fetch_all(pool)
    .await?
    {
        let thread_id: String = row.get("thread_id");
        if !exported.contains(thread_id.as_str()) {
            continue;
        }
        push(
            &mut comments,
            thread_id,
            json!({
                "id": row.get::<String, _>("id"),
                "author": people.of(row.get("author_id")),
                "body": row.get::<String, _>("body_text"),
                "created_at": time(row.get("created_at")),
                "edited_at": optional_time(row.get("edited_at")),
                "deleted": row.get::<Option<i64>, _>("deleted_at").is_some(),
            }),
        );
    }
    let pages: Vec<Value> = order
        .into_iter()
        .map(|page_id| {
            let (path, title) = &paths[&page_id];
            let threads: Vec<Value> = threads
                .remove(&page_id)
                .unwrap_or_default()
                .into_iter()
                .map(|(id, mut thread)| {
                    thread["comments"] = json!(comments.remove(&id).unwrap_or_default());
                    thread
                })
                .collect();
            json!({
                "page_id": page_id,
                "title": title,
                "path": path,
                "threads": threads,
            })
        })
        .collect();
    zip.json("pages/comments.json".to_owned(), &json!(pages))
        .await
}

async fn chat(
    source: &Source<'_>,
    zip: &ZipSink,
    people: &People,
    files: &mut Files,
) -> Result<(), ExportError> {
    let pool = source.database.pool();
    let conversations = sqlx::query(
        "SELECT id, kind, name, topic, is_default, archived_at, created_by, created_at \
         FROM chat_conversations WHERE workspace_id = $1 AND ((kind = 'public' AND $3 = 0) \
         OR (kind <> 'public' AND EXISTS (SELECT 1 FROM chat_members \
         WHERE chat_members.conversation_id = chat_conversations.id AND chat_members.user_id = $2))) \
         ORDER BY kind DESC, name, id",
    )
    .bind(source.workspace_id.to_string())
    .bind(source.actor_id.to_string())
    .bind(i64::from(source.mode == ExportMode::Personal))
    .fetch_all(pool)
    .await?;
    let mut names = NameSet::default();
    for conversation in conversations {
        if source.cancel.is_cancelled() {
            return Err(ExportError::Cancelled);
        }
        let id: String = conversation.get("id");
        let kind: String = conversation.get("kind");
        let fetch = |sql: &'static str| sqlx::query(sql).bind(id.clone()).fetch_all(pool);
        let member_ids: Vec<String> = fetch(
            "SELECT user_id FROM chat_members WHERE conversation_id = $1 ORDER BY joined_at, user_id",
        )
        .await?
        .into_iter()
        .map(|row| row.get("user_id"))
        .collect();
        let mut reactions: HashMap<String, Vec<(String, String)>> = HashMap::new();
        for row in fetch(
            "SELECT chat_reactions.message_id, chat_reactions.emoji, chat_reactions.user_id \
             FROM chat_reactions JOIN chat_messages ON chat_messages.id = chat_reactions.message_id \
             WHERE chat_messages.conversation_id = $1 ORDER BY chat_reactions.created_at, chat_reactions.user_id",
        )
        .await?
        {
            reactions
                .entry(row.get("message_id"))
                .or_default()
                .push((row.get("emoji"), row.get("user_id")));
        }
        let mut message_files = HashMap::new();
        for row in fetch(
            "SELECT chat_message_files.id, chat_message_files.message_id, chat_message_files.file_name, \
             chat_message_files.mime_type, chat_message_files.size_bytes, chat_message_files.created_at, \
             attachment_blobs.id AS blob_id, attachment_blobs.storage_key, \
             attachment_blobs.deleted_at AS blob_deleted_at FROM chat_message_files \
             JOIN attachment_blobs ON attachment_blobs.id = chat_message_files.blob_id \
             WHERE chat_message_files.conversation_id = $1 AND chat_message_files.message_id IS NOT NULL \
             ORDER BY chat_message_files.created_at, chat_message_files.id",
        )
        .await?
        {
            let name: String = row.get("file_name");
            let media_type: String = row.get("mime_type");
            push(
                &mut message_files,
                row.get("message_id"),
                json!({
                    "id": row.get::<String, _>("id"),
                    "blob_id": row.get::<String, _>("blob_id"),
                    "name": name,
                    "media_type": media_type,
                    "size_bytes": row.get::<i64, _>("size_bytes"),
                    "path": files.add(&row, &name, &media_type),
                }),
            );
        }
        let mut messages: Vec<Value> = Vec::new();
        let mut roots: HashMap<String, usize> = HashMap::new();
        for row in fetch(
            "SELECT id, thread_root_id, kind, author_id, body, reply_to_id, forward_of_id, pinned_at, \
             edited_at, deleted_at, created_at, bot_name, blocks FROM chat_messages WHERE conversation_id = $1 \
             ORDER BY id",
        )
        .await?
        {
            let message_id: String = row.get("id");
            let mut grouped: Vec<(String, Vec<String>)> = Vec::new();
            for (emoji, user) in reactions.remove(&message_id).unwrap_or_default() {
                match grouped.iter_mut().find(|(seen, _)| *seen == emoji) {
                    Some((_, users)) => users.push(user),
                    None => grouped.push((emoji, vec![user])),
                }
            }
            let reactions: Vec<Value> = grouped
                .into_iter()
                .map(|(emoji, users)| {
                    let users: Vec<Value> =
                        users.into_iter().map(|user| people.of(Some(user))).collect();
                    json!({"emoji": emoji, "users": users})
                })
                .collect();
            let mut message = Map::new();
            message.insert("id".to_owned(), json!(message_id));
            message.insert("kind".to_owned(), json!(row.get::<String, _>("kind")));
            message.insert("author".to_owned(), people.of(row.get("author_id")));
            // Set when an integration (an incoming webhook) posted it; `author` set the webhook up.
            if let Some(bot_name) = row.get::<Option<String>, _>("bot_name") {
                message.insert("bot_name".to_owned(), json!(bot_name));
            }
            // An integration's card, as it was posted (`body` is its plain text).
            if let Some(blocks) = row.get::<Option<String>, _>("blocks")
                && let Ok(blocks) = serde_json::from_str::<Value>(&blocks)
            {
                message.insert("blocks".to_owned(), blocks);
            }
            let body: String = row.get("body");
            people.mentioned_in(&body);
            message.insert("body".to_owned(), json!(body));
            message.insert("created_at".to_owned(), time(row.get("created_at")));
            message.insert("edited_at".to_owned(), optional_time(row.get("edited_at")));
            message.insert(
                "deleted".to_owned(),
                json!(row.get::<Option<i64>, _>("deleted_at").is_some()),
            );
            message.insert(
                "pinned".to_owned(),
                json!(row.get::<Option<i64>, _>("pinned_at").is_some()),
            );
            message.insert(
                "reply_to_id".to_owned(),
                json!(row.get::<Option<String>, _>("reply_to_id")),
            );
            message.insert(
                "forward_of_id".to_owned(),
                json!(row.get::<Option<String>, _>("forward_of_id")),
            );
            message.insert("reactions".to_owned(), json!(reactions));
            message.insert(
                "files".to_owned(),
                json!(message_files.remove(&message_id).unwrap_or_default()),
            );
            let root = row
                .get::<Option<String>, _>("thread_root_id")
                .and_then(|root| roots.get(&root).copied());
            match root {
                Some(index) => {
                    if let Some(Value::Array(replies)) = messages[index].get_mut("replies") {
                        replies.push(Value::Object(message));
                    }
                }
                None => {
                    message.insert("replies".to_owned(), json!([]));
                    roots.insert(message_id, messages.len());
                    messages.push(Value::Object(message));
                }
            }
        }
        let title = if kind == "dm" {
            let others: Vec<String> = member_ids
                .iter()
                .filter_map(|member| people.names.get(member).cloned())
                .collect();
            format!("DM - {}", others.join(", "))
        } else {
            conversation.get::<String, _>("name")
        };
        let file = names.claim(
            &sanitize_segment(&title, STEM_MAX_CHARS, "conversation"),
            &["json"],
        );
        let members: Vec<Value> = member_ids
            .into_iter()
            .map(|member| people.of(Some(member)))
            .collect();
        let document = json!({
            "id": id,
            "kind": kind,
            "name": conversation.get::<String, _>("name"),
            "topic": conversation.get::<Option<String>, _>("topic"),
            "default": conversation.get::<bool, _>("is_default"),
            "archived": conversation.get::<Option<i64>, _>("archived_at").is_some(),
            "created_by": people.of(conversation.get("created_by")),
            "created_at": time(conversation.get("created_at")),
            "members": members,
            "messages": messages,
        });
        zip.json(format!("chat/{file}.json"), &document).await?;
    }
    Ok(())
}
