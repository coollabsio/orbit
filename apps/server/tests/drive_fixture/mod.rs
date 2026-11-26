//! Shared fixture for the Drive tests: a workspace with an owner, extra members, the attachment storage and a
//! router that takes requests as a given user. Use it with `mod drive_fixture;`.
//!
//! Later Drive tests add the Drive router here, so every test file sees the same app.

#![allow(dead_code)]

use std::sync::Arc;

use axum::body::{Body, to_bytes};
use axum::http::{Request, StatusCode, header};
use orbit_domain::WorkspaceRole;
use orbit_platform::{
    AttachmentMutationCoordinator, AuthenticatedUser, Id, LocalBlobStore, ObjectStorage,
    PasswordService, TestDatabase, TieredBlobStore, TimestampMillis, UploadLimits, UploadService,
};
use orbit_server::auth_routes::{AuthState, CookieMode, auth_router};
use orbit_server::drive::routes::{DriveState, drive_router};
use orbit_server::page_routes::{PageState, page_router};
use orbit_server::repositories::api_tokens::{ApiTokenRepository, ApiTokenScope};
use orbit_server::repositories::identity::{IdentityRepository, SetupRequest};
use orbit_server::repositories::mail::MailRepository;
use orbit_server::task_routes::{TaskState, task_router};
use orbit_server::workspace_routes::{WorkspaceState, workspace_router};
use serde_json::Value;
use tower::ServiceExt;

pub const MAIL_APP_KEY: [u8; 32] = [23; 32];

/// A signed-in user: the id and the session cookie to send. An API token user (see [`Fixture::token_user`])
/// holds `Bearer orb_…` in `cookie`, and `apply` sends it as the `Authorization` header instead.
#[derive(Clone, Debug)]
pub struct TestUser {
    pub id: String,
    pub cookie: String,
}

impl TestUser {
    /// Adds the credential of this user to a request.
    pub fn apply(&self, builder: axum::http::request::Builder) -> axum::http::request::Builder {
        if self.cookie.starts_with("Bearer ") {
            builder.header(header::AUTHORIZATION, &self.cookie)
        } else {
            builder.header(header::COOKIE, &self.cookie)
        }
    }
}

pub struct Fixture {
    _root: tempfile::TempDir,
    database: TestDatabase,
    identity: Arc<IdentityRepository>,
    pub store: LocalBlobStore,
    /// No bucket until a test configures one; the uploads then go to it.
    pub storage: ObjectStorage,
    pub uploads: UploadService,
    /// Mail, for the tests that save mail files to Drive; the app reads parts through it.
    pub mail: Arc<MailRepository>,
    pub app: axum::Router,
    pub workspace_id: String,
    pub owner: TestUser,
}

impl Fixture {
    pub async fn new() -> Self {
        let root = tempfile::tempdir().unwrap();
        let database = TestDatabase::new().await.unwrap();
        let identity = Arc::new(IdentityRepository::new((*database).clone()));
        let now = TimestampMillis::now();
        identity
            .store_setup_token(
                "operator-secret",
                TimestampMillis::from_millis(now.as_millis() + 60_000),
            )
            .await
            .unwrap();
        let setup = identity
            .complete_setup(
                SetupRequest {
                    token: "operator-secret".to_owned(),
                    email: "owner@example.com".to_owned(),
                    display_name: "Owner".to_owned(),
                    password_hash: PasswordService::default()
                        .hash("correct horse battery")
                        .unwrap(),
                    workspace_name: "Orbit".to_owned(),
                    project_name: "General".to_owned(),
                },
                now,
            )
            .await
            .unwrap();
        let store = LocalBlobStore::new(root.path().join("attachments"));
        let storage = ObjectStorage::default();
        let mutations = AttachmentMutationCoordinator::default();
        let uploads = UploadService::new(
            (*database).clone(),
            Arc::new(TieredBlobStore::new(
                store.clone(),
                storage.clone(),
                mutations.clone(),
            )),
            mutations,
            UploadLimits::default(),
        );
        let mail = Arc::new(MailRepository::new(
            (*database).clone(),
            uploads.clone(),
            MAIL_APP_KEY,
        ));
        let app = page_router(PageState::new(Arc::clone(&identity), CookieMode::secure()))
            .merge(drive_router(
                DriveState::new(Arc::clone(&identity), CookieMode::secure())
                    .with_uploads(uploads.clone(), storage.clone())
                    .with_mail(Arc::clone(&mail))
                    .with_tokens(Arc::new(ApiTokenRepository::new((*database).clone()))),
            ))
            .merge(workspace_router(WorkspaceState::new(
                Arc::clone(&identity),
                "https://orbit.test".to_owned(),
                CookieMode::secure(),
            )))
            .merge(auth_router(AuthState::new(
                Arc::clone(&identity),
                CookieMode::secure(),
            )))
            .merge(task_router(TaskState::new(
                Arc::clone(&identity),
                CookieMode::secure(),
            )));
        Self {
            _root: root,
            database,
            identity,
            store,
            storage,
            uploads,
            mail,
            app,
            workspace_id: setup.workspace_id.to_string(),
            owner: TestUser {
                id: setup.user_id.to_string(),
                cookie: format!("__Host-orbit_session={}", setup.session.token),
            },
        }
    }

    pub fn db(&self) -> &TestDatabase {
        &self.database
    }

    /// Adds a user to the workspace with `role` and signs them in.
    pub async fn member(&self, name: &str, role: WorkspaceRole) -> TestUser {
        let id = Id::new_v7();
        let email = format!("{}@example.com", name.to_lowercase());
        let now = TimestampMillis::now();
        sqlx::query(
            "INSERT INTO users (id, email, normalized_email, display_name, password_hash, created_at, updated_at) \
             VALUES ($1, $2, $3, $4, 'unused', $5, $6)",
        )
        .bind(id.to_string())
        .bind(&email)
        .bind(&email)
        .bind(name)
        .bind(now.as_millis())
        .bind(now.as_millis())
        .execute(self.database.pool())
        .await
        .unwrap();
        sqlx::query(
            "INSERT INTO memberships (id, workspace_id, user_id, role, version, created_at, updated_at) \
             VALUES ($1, $2, $3, $4, 0, $5, $6)",
        )
        .bind(Id::new_v7().to_string())
        .bind(&self.workspace_id)
        .bind(id.to_string())
        .bind(role.as_str())
        .bind(now.as_millis())
        .bind(now.as_millis())
        .execute(self.database.pool())
        .await
        .unwrap();
        let session = self
            .identity
            .create_session(
                &AuthenticatedUser {
                    id,
                    email,
                    display_name: name.to_owned(),
                },
                now,
            )
            .await
            .unwrap();
        TestUser {
            id: id.to_string(),
            cookie: format!("__Host-orbit_session={}", session.token),
        }
    }

    /// Inserts a personal drive of `owner` and returns its id.
    pub async fn personal_drive(&self, owner: &TestUser) -> Id {
        self.insert_drive("personal", Some(&owner.id), None, None)
            .await
    }

    /// Inserts a shared drive named `name`, linked to `project_id` when given.
    pub async fn shared_drive(&self, name: &str, project_id: Option<&str>) -> Id {
        self.insert_drive("shared", None, Some(name), project_id)
            .await
    }

    async fn insert_drive(
        &self,
        kind: &str,
        owner: Option<&str>,
        name: Option<&str>,
        project_id: Option<&str>,
    ) -> Id {
        let id = Id::new_v7();
        let now = TimestampMillis::now().as_millis();
        sqlx::query(
            "INSERT INTO drives (id, workspace_id, kind, owner_user_id, name, project_id, created_by, created_at, \
             updated_at, version) VALUES ($1, $2, $3, $4, $5, $6, $7, $8, $8, 0)",
        )
        .bind(id.to_string())
        .bind(&self.workspace_id)
        .bind(kind)
        .bind(owner)
        .bind(name)
        .bind(project_id)
        .bind(&self.owner.id)
        .bind(now)
        .execute(self.database.pool())
        .await
        .unwrap();
        id
    }

    pub async fn drive_member(&self, drive: Id, user: &TestUser, role: &str) {
        sqlx::query(
            "INSERT INTO drive_members (drive_id, user_id, role, added_by, created_at) VALUES ($1, $2, $3, $4, $5)",
        )
        .bind(drive.to_string())
        .bind(&user.id)
        .bind(role)
        .bind(&self.owner.id)
        .bind(TimestampMillis::now().as_millis())
        .execute(self.database.pool())
        .await
        .unwrap();
    }

    /// Inserts a folder (`file` when `folder` is false) and returns its id.
    pub async fn item(&self, drive: Id, parent: Option<Id>, name: &str, folder: bool) -> Id {
        let id = Id::new_v7();
        let now = TimestampMillis::now().as_millis();
        sqlx::query(
            "INSERT INTO drive_items (id, workspace_id, drive_id, parent_id, kind, name, name_key, created_by, \
             updated_by, created_at, updated_at, version) VALUES ($1, $2, $3, $4, $5, $6, $7, $8, $8, $9, $9, 0)",
        )
        .bind(id.to_string())
        .bind(&self.workspace_id)
        .bind(drive.to_string())
        .bind(parent.map(|parent| parent.to_string()))
        .bind(if folder { "folder" } else { "file" })
        .bind(name)
        .bind(name.to_lowercase())
        .bind(&self.owner.id)
        .bind(now)
        .execute(self.database.pool())
        .await
        .unwrap();
        id
    }

    pub async fn share(&self, item: Id, user: &TestUser, role: &str) {
        sqlx::query(
            "INSERT INTO drive_shares (item_id, user_id, role, shared_by, created_at) VALUES ($1, $2, $3, $4, $5)",
        )
        .bind(item.to_string())
        .bind(&user.id)
        .bind(role)
        .bind(&self.owner.id)
        .bind(TimestampMillis::now().as_millis())
        .execute(self.database.pool())
        .await
        .unwrap();
    }

    /// The id of the workspace's first project.
    pub async fn project_id(&self) -> String {
        sqlx::query_scalar("SELECT id FROM projects WHERE workspace_id = $1 ORDER BY id LIMIT 1")
            .bind(&self.workspace_id)
            .fetch_one(self.database.pool())
            .await
            .unwrap()
    }

    /// An API token of `user` (an owner or admin) with `scopes`, as a user that `request` and the test helpers
    /// send as a bearer.
    pub async fn token_user(&self, user: &TestUser, scopes: &[ApiTokenScope]) -> TestUser {
        let issued = ApiTokenRepository::new((*self.database).clone())
            .create(
                self.workspace_id.parse().unwrap(),
                user.id.parse().unwrap(),
                format!("drive-{}", Id::new_v7()),
                Vec::<Id>::new(),
                scopes,
                false,
                None,
                "test",
                TimestampMillis::now(),
            )
            .await
            .unwrap();
        TestUser {
            id: user.id.clone(),
            cookie: format!("Bearer {}", issued.token),
        }
    }

    /// Sends a request as `user`. An empty response body comes back as `Value::Null`.
    pub async fn request(
        &self,
        method: &str,
        path: &str,
        user: &TestUser,
        body: Option<Value>,
    ) -> (StatusCode, Value) {
        let builder = Request::builder().method(method).uri(path);
        let builder = user.apply(builder);
        let request = match body {
            Some(value) => builder
                .header(header::CONTENT_TYPE, "application/json")
                .body(Body::from(value.to_string())),
            None => builder.body(Body::empty()),
        }
        .unwrap();
        let response = self.app.clone().oneshot(request).await.unwrap();
        let status = response.status();
        let bytes = to_bytes(response.into_body(), usize::MAX).await.unwrap();
        let value = if bytes.is_empty() {
            Value::Null
        } else {
            serde_json::from_slice(&bytes).unwrap_or(Value::Null)
        };
        (status, value)
    }
}
