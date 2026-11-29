use std::sync::Arc;

use axum::body::{Body, to_bytes};
use axum::http::{Request, StatusCode, header};
use orbit_platform::{
    AuthenticatedUser, HttpPlatformLayer, Id, LocalBlobStore, OriginPolicy, PasswordService,
    TestDatabase, TimestampMillis, WorkerConfig,
};
use orbit_server::auth_routes::CookieMode;
use orbit_server::repositories::api_tokens::{ApiTokenError, ApiTokenRepository, ApiTokenScope};
use orbit_server::repositories::identity::{IdentityRepository, SetupRequest};
use orbit_server::repositories::workspaces::WorkspaceRepository;
use orbit_server::workspace_routes::{WorkspaceState, workspace_router};
use serde_json::{Value, json};
use tower::ServiceExt;

#[tokio::test]
async fn invitation_preview_is_public_read_only_and_rejects_inactive_tokens() {
    let database = TestDatabase::new().await.unwrap();
    let identity = Arc::new(IdentityRepository::new((*database).clone()));
    let setup = setup_owner(&identity).await;
    let owner_cookie = format!("__Host-orbit_session={}", setup.1);
    let app = workspace_router(WorkspaceState::new(
        Arc::clone(&identity),
        "https://orbit.test".to_owned(),
        CookieMode::secure(),
    ))
    .layer(HttpPlatformLayer::new(OriginPolicy::new(
        "https://orbit.test",
    )));
    let path = "/api/v1/workspaces/invitations/preview";

    for state in [
        "pending",
        "existing_account",
        "expired",
        "accepted_at",
        "revoked_at",
        "replaced_at",
    ] {
        let email = format!("{state}@example.com");
        if state == "existing_account" {
            create_user(&database, &identity, &email, "Existing").await;
        }
        let invitation = app
            .clone()
            .oneshot(json_request(
                "POST",
                &format!("/api/v1/workspaces/{}/invitations", setup.0),
                &owner_cookie,
                json!({"email": email, "role": "member", "delivery": "manual"}),
            ))
            .await
            .unwrap();
        assert_eq!(invitation.status(), StatusCode::CREATED);
        let invitation = response_json(invitation).await;
        let id = invitation["invitation"]["id"].as_str().unwrap();
        let token = invitation["url"]
            .as_str()
            .unwrap()
            .split("token=")
            .nth(1)
            .unwrap();
        if state == "expired" {
            sqlx::query("UPDATE workspace_invitations SET expires_at = 0 WHERE id = $1")
                .bind(id)
                .execute(database.pool())
                .await
                .unwrap();
        } else if state.ends_with("_at") {
            sqlx::query(sqlx::AssertSqlSafe(format!(
                "UPDATE workspace_invitations SET {state} = 1 WHERE id = $1"
            )))
            .bind(id)
            .execute(database.pool())
            .await
            .unwrap();
        }
        for _ in 0..2 {
            let response = app
                .clone()
                .oneshot(json_request_without_cookie(
                    "POST",
                    path,
                    json!({"token": token}),
                ))
                .await
                .unwrap();
            assert_eq!(
                response.headers().get(header::CACHE_CONTROL).unwrap(),
                "no-store"
            );
            if state == "pending" || state == "existing_account" {
                assert_eq!(response.status(), StatusCode::OK);
                assert_eq!(
                    response_json(response).await,
                    json!({"email": email, "workspace_name": "Orbit", "channels": []})
                );
            } else {
                assert_eq!(response.status(), StatusCode::NOT_FOUND);
                assert_eq!(
                    response_json(response).await["code"],
                    "invitation_not_found"
                );
            }
        }
        if state == "pending" {
            let user = create_user(&database, &identity, &email, "Invited").await;
            WorkspaceRepository::new((*database).clone())
                .accept_invitation(
                    token,
                    user.0,
                    &email,
                    "after-preview",
                    TimestampMillis::now(),
                )
                .await
                .unwrap();
        }
    }
    for token in ["unknown", ""] {
        let response = app
            .clone()
            .oneshot(json_request_without_cookie(
                "POST",
                path,
                json!({"token": token}),
            ))
            .await
            .unwrap();
        assert_eq!(response.status(), StatusCode::NOT_FOUND);
        assert_eq!(
            response.headers().get(header::CACHE_CONTROL).unwrap(),
            "no-store"
        );
        assert_eq!(
            response_json(response).await["code"],
            "invitation_not_found"
        );
    }
}

#[tokio::test]
async fn workspace_memberships_invitations_and_audit_are_path_scoped() {
    let database = TestDatabase::new().await.unwrap();
    let identity = Arc::new(IdentityRepository::new((*database).clone()));
    let setup = setup_owner(&identity).await;
    let owner_cookie = format!("__Host-orbit_session={}", setup.1);
    let app = workspace_router(WorkspaceState::new(
        Arc::clone(&identity),
        "https://orbit.test".to_owned(),
        CookieMode::secure(),
    ))
    .layer(HttpPlatformLayer::new(OriginPolicy::new(
        "https://orbit.test",
    )));

    let listed = app
        .clone()
        .oneshot(cookie_request("GET", "/api/v1/workspaces", &owner_cookie))
        .await
        .unwrap();
    assert_eq!(listed.status(), StatusCode::OK);
    let listed = response_json(listed).await;
    assert_eq!(listed[0]["id"], setup.0);
    assert_eq!(listed[0]["role"], "owner");
    let permissions = listed[0]["permissions"].as_array().unwrap();
    assert!(permissions.contains(&json!("workspace.delete")));
    assert!(permissions.contains(&json!("members.manage")));

    let created = app
        .clone()
        .oneshot(json_request(
            "POST",
            "/api/v1/workspaces",
            &owner_cookie,
            json!({"name": "Second"}),
        ))
        .await
        .unwrap();
    assert_eq!(created.status(), StatusCode::CREATED);
    let second = response_json(created).await["id"]
        .as_str()
        .unwrap()
        .to_owned();

    let invite = app
        .clone()
        .oneshot(json_request(
            "POST",
            &format!("/api/v1/workspaces/{second}/invitations"),
            &owner_cookie,
            json!({"email": "Member@Example.com", "role": "member", "delivery": "manual"}),
        ))
        .await
        .unwrap();
    assert_eq!(invite.status(), StatusCode::CREATED);
    let invite = response_json(invite).await;
    assert_eq!(invite["invitation"]["delivery"], "manual");
    assert!(invite["url"].as_str().unwrap().contains("token="));

    let foreign_invitation = app
        .clone()
        .oneshot(cookie_request(
            "DELETE",
            &format!(
                "/api/v1/workspaces/{}/invitations/{}",
                setup.0,
                invite["invitation"]["id"].as_str().unwrap()
            ),
            &owner_cookie,
        ))
        .await
        .unwrap();
    assert_eq!(foreign_invitation.status(), StatusCode::NOT_FOUND);

    for email in ["page-a@example.com", "page-b@example.com"] {
        let created = app
            .clone()
            .oneshot(json_request(
                "POST",
                &format!("/api/v1/workspaces/{second}/invitations"),
                &owner_cookie,
                json!({"email": email, "role": "member", "delivery": "manual"}),
            ))
            .await
            .unwrap();
        assert_eq!(created.status(), StatusCode::CREATED);
    }

    let invitations = app
        .clone()
        .oneshot(cookie_request(
            "GET",
            &format!("/api/v1/workspaces/{second}/invitations"),
            &owner_cookie,
        ))
        .await
        .unwrap();
    let invitations = response_json(invitations).await;
    assert_eq!(invitations["items"][0]["email"], "Member@Example.com");
    assert!(invitations["items"][0].get("token").is_none());
    assert!(invitations["items"][0].get("url").is_none());

    let first_page = response_json(
        app.clone()
            .oneshot(cookie_request(
                "GET",
                &format!("/api/v1/workspaces/{second}/invitations?limit=2"),
                &owner_cookie,
            ))
            .await
            .unwrap(),
    )
    .await;
    assert_eq!(first_page["items"].as_array().unwrap().len(), 2);
    let cursor = first_page["next_cursor"].as_str().unwrap();
    let second_page = response_json(
        app.clone()
            .oneshot(cookie_request(
                "GET",
                &format!("/api/v1/workspaces/{second}/invitations?limit=2&cursor={cursor}"),
                &owner_cookie,
            ))
            .await
            .unwrap(),
    )
    .await;
    assert_eq!(second_page["items"].as_array().unwrap().len(), 1);
    assert_ne!(first_page["items"][0]["id"], second_page["items"][0]["id"]);

    let wrong_scope = app
        .clone()
        .oneshot(cookie_request(
            "GET",
            &format!("/api/v1/workspaces/{}/invitations", setup.0),
            &owner_cookie,
        ))
        .await
        .unwrap();
    assert_eq!(wrong_scope.status(), StatusCode::OK);
    assert!(
        response_json(wrong_scope).await["items"]
            .as_array()
            .unwrap()
            .is_empty()
    );

    let audit = app
        .oneshot(cookie_request(
            "GET",
            &format!("/api/v1/workspaces/{second}/audit"),
            &owner_cookie,
        ))
        .await
        .unwrap();
    assert_eq!(audit.status(), StatusCode::OK);
    let audit = response_json(audit).await;
    assert!(
        audit["items"]
            .as_array()
            .unwrap()
            .iter()
            .all(|event| event["workspace_id"] == second)
    );
}

#[tokio::test]
async fn invitation_acceptance_enforces_identity_provenance_and_single_use() {
    let database = TestDatabase::new().await.unwrap();
    let identity = Arc::new(IdentityRepository::new((*database).clone()));
    let setup = setup_owner(&identity).await;
    let owner_cookie = format!("__Host-orbit_session={}", setup.1);
    let member = create_user(&database, &identity, "member@example.com", "Member").await;
    let wrong = create_user(&database, &identity, "wrong@example.com", "Wrong").await;
    let app = workspace_router(WorkspaceState::new(
        Arc::clone(&identity),
        "https://orbit.test".to_owned(),
        CookieMode::secure(),
    ))
    .layer(HttpPlatformLayer::new(OriginPolicy::new(
        "https://orbit.test",
    )));

    let issued = app
        .clone()
        .oneshot(json_request(
            "POST",
            &format!("/api/v1/workspaces/{}/invitations", setup.0),
            &owner_cookie,
            json!({"email": "MEMBER@example.com", "role": "member", "delivery": "manual"}),
        ))
        .await
        .unwrap();
    assert_eq!(issued.status(), StatusCode::CREATED);
    let issued = response_json(issued).await;
    let token = issued["url"]
        .as_str()
        .unwrap()
        .split("token=")
        .nth(1)
        .unwrap();

    let mismatch = app
        .clone()
        .oneshot(json_request(
            "POST",
            "/api/v1/workspaces/invitations/accept",
            &wrong.1,
            json!({"token": token}),
        ))
        .await
        .unwrap();
    assert_eq!(mismatch.status(), StatusCode::FORBIDDEN);
    assert_eq!(
        response_json(mismatch).await["code"],
        "invitation_email_mismatch"
    );

    let accepted = app
        .clone()
        .oneshot(json_request(
            "POST",
            "/api/v1/workspaces/invitations/accept",
            &member.1,
            json!({"token": token}),
        ))
        .await
        .unwrap();
    assert_eq!(accepted.status(), StatusCode::OK);
    let accepted = response_json(accepted).await;
    assert_eq!(accepted["created"], true);
    assert_eq!(accepted["email_verified"], false);
    let verified: Option<i64> =
        sqlx::query_scalar("SELECT email_verified_at FROM users WHERE id = $1")
            .bind(member.0.to_string())
            .fetch_one(database.pool())
            .await
            .unwrap();
    assert_eq!(verified, None, "manual links do not verify email ownership");

    let reused = app
        .clone()
        .oneshot(json_request(
            "POST",
            "/api/v1/workspaces/invitations/accept",
            &member.1,
            json!({"token": token}),
        ))
        .await
        .unwrap();
    assert_eq!(reused.status(), StatusCode::NOT_FOUND);

    let forbidden_real = app
        .clone()
        .oneshot(cookie_request(
            "GET",
            &format!("/api/v1/workspaces/{}/members", setup.0),
            &wrong.1,
        ))
        .await
        .unwrap();
    let forbidden_unknown = app
        .oneshot(cookie_request(
            "GET",
            &format!("/api/v1/workspaces/{}/members", Id::new_v7()),
            &wrong.1,
        ))
        .await
        .unwrap();
    assert_eq!(forbidden_real.status(), StatusCode::NOT_FOUND);
    assert_eq!(forbidden_unknown.status(), StatusCode::NOT_FOUND);
    assert_eq!(
        response_json(forbidden_real).await["code"],
        response_json(forbidden_unknown).await["code"]
    );
}

#[tokio::test]
async fn owners_and_admins_manage_members_without_crossing_global_account_scope() {
    let database = TestDatabase::new().await.unwrap();
    let identity = Arc::new(IdentityRepository::new((*database).clone()));
    let setup = setup_owner(&identity).await;
    let owner_cookie = format!("__Host-orbit_session={}", setup.1);
    let admin = create_user(&database, &identity, "admin@example.com", "Admin").await;
    let member = create_user(&database, &identity, "member2@example.com", "Member").await;
    let existing = create_user(&database, &identity, "existing@example.com", "Existing").await;
    let app = workspace_router(WorkspaceState::new(
        Arc::clone(&identity),
        "https://orbit.test".to_owned(),
        CookieMode::secure(),
    ))
    .layer(HttpPlatformLayer::new(OriginPolicy::new(
        "https://orbit.test",
    )));

    invite_and_accept(
        &app,
        &setup.0,
        &owner_cookie,
        "admin@example.com",
        "admin",
        &admin.1,
    )
    .await;

    let revoked =
        create_invitation(&app, &setup.0, &admin.1, "member2@example.com", "member").await;
    let revoke = app
        .clone()
        .oneshot(cookie_request(
            "DELETE",
            &format!(
                "/api/v1/workspaces/{}/invitations/{}",
                setup.0,
                revoked["invitation"]["id"].as_str().unwrap()
            ),
            &admin.1,
        ))
        .await
        .unwrap();
    assert_eq!(revoke.status(), StatusCode::NO_CONTENT);
    let revoked_accept = accept_url(&app, &member.1, revoked["url"].as_str().unwrap()).await;
    assert_eq!(revoked_accept.status(), StatusCode::NOT_FOUND);

    let old = create_invitation(&app, &setup.0, &admin.1, "member2@example.com", "member").await;
    let replacement =
        create_invitation(&app, &setup.0, &admin.1, "MEMBER2@example.com", "member").await;
    assert_eq!(
        accept_url(&app, &member.1, old["url"].as_str().unwrap())
            .await
            .status(),
        StatusCode::NOT_FOUND
    );
    assert_eq!(
        accept_url(&app, &member.1, replacement["url"].as_str().unwrap())
            .await
            .status(),
        StatusCode::OK
    );

    let idempotent =
        create_invitation(&app, &setup.0, &admin.1, "existing@example.com", "member").await;
    let existing_membership = Id::new_v7();
    let now = TimestampMillis::now();
    sqlx::query(
        "INSERT INTO memberships (id, workspace_id, user_id, role, version, created_at, updated_at) \
         VALUES ($1, $2, $3, 'member', 0, $4, $5)",
    )
    .bind(existing_membership.to_string())
    .bind(&setup.0)
    .bind(existing.0.to_string())
    .bind(now.as_millis())
    .bind(now.as_millis())
    .execute(database.pool())
    .await
    .unwrap();
    let accepted = accept_url(&app, &existing.1, idempotent["url"].as_str().unwrap()).await;
    assert_eq!(accepted.status(), StatusCode::OK);
    let accepted = response_json(accepted).await;
    assert_eq!(accepted["created"], false);
    assert_eq!(accepted["membership_id"], existing_membership.to_string());

    let members = app
        .clone()
        .oneshot(cookie_request(
            "GET",
            &format!("/api/v1/workspaces/{}/members?limit=100", setup.0),
            &owner_cookie,
        ))
        .await
        .unwrap();
    let members = response_json(members).await;
    // The caller is the owner: the owner row is protected, the admin row is fully manageable.
    for item in members["items"].as_array().unwrap() {
        let is_owner = item["role"] == "owner";
        assert_eq!(item["can_change_role"], !is_owner, "{item}");
        assert_eq!(item["can_remove"], !is_owner, "{item}");
        assert_eq!(item["can_transfer_ownership"], !is_owner, "{item}");
    }
    let owner_membership = members["items"]
        .as_array()
        .unwrap()
        .iter()
        .find(|item| item["role"] == "owner")
        .unwrap()["id"]
        .as_str()
        .unwrap()
        .to_owned();
    let admin_membership = members["items"]
        .as_array()
        .unwrap()
        .iter()
        .find(|item| item["user_id"] == admin.0.to_string())
        .unwrap()["id"]
        .as_str()
        .unwrap()
        .to_owned();

    let protected = app
        .clone()
        .oneshot(cookie_request(
            "DELETE",
            &format!(
                "/api/v1/workspaces/{}/members/{owner_membership}?expected_version=0",
                setup.0
            ),
            &owner_cookie,
        ))
        .await
        .unwrap();
    assert_eq!(protected.status(), StatusCode::CONFLICT);
    assert_eq!(
        response_json(protected).await["code"],
        "ownership_transfer_required"
    );

    let admin_cannot_alter_owner = app
        .clone()
        .oneshot(cookie_request(
            "DELETE",
            &format!(
                "/api/v1/workspaces/{}/members/{owner_membership}?expected_version=0",
                setup.0
            ),
            &admin.1,
        ))
        .await
        .unwrap();
    assert_eq!(admin_cannot_alter_owner.status(), StatusCode::FORBIDDEN);

    let transfer = app
        .clone()
        .oneshot(json_request(
            "POST",
            &format!("/api/v1/workspaces/{}/transfer-ownership", setup.0),
            &owner_cookie,
            json!({"membership_id": admin_membership, "expected_version": 0, "membership_version": 0}),
        ))
        .await
        .unwrap();
    assert_eq!(transfer.status(), StatusCode::NO_CONTENT);
    let remove_old_owner = app
        .clone()
        .oneshot(cookie_request(
            "DELETE",
            &format!(
                "/api/v1/workspaces/{}/members/{owner_membership}?expected_version=1",
                setup.0
            ),
            &admin.1,
        ))
        .await
        .unwrap();
    assert_eq!(remove_old_owner.status(), StatusCode::NO_CONTENT);

    identity
        .create_session(
            &AuthenticatedUser {
                id: member.0,
                email: "member2@example.com".to_owned(),
                display_name: "Member".to_owned(),
            },
            TimestampMillis::now(),
        )
        .await
        .unwrap();
    let workspace_admin_cannot_suspend = app
        .clone()
        .oneshot(json_request(
            "POST",
            &format!("/api/v1/admin/users/{}/suspension", member.0),
            &admin.1,
            json!({"suspended": true}),
        ))
        .await
        .unwrap();
    assert_eq!(
        workspace_admin_cannot_suspend.status(),
        StatusCode::FORBIDDEN
    );
    let suspend = app
        .clone()
        .oneshot(json_request(
            "POST",
            &format!("/api/v1/admin/users/{}/suspension", member.0),
            &owner_cookie,
            json!({"suspended": true}),
        ))
        .await
        .unwrap();
    assert_eq!(suspend.status(), StatusCode::NO_CONTENT);
    let active_sessions: i64 = sqlx::query_scalar(
        "SELECT COUNT(*) FROM sessions WHERE user_id = $1 AND revoked_at IS NULL",
    )
    .bind(member.0.to_string())
    .fetch_one(database.pool())
    .await
    .unwrap();
    assert_eq!(active_sessions, 0);
    let suspended = app
        .clone()
        .oneshot(cookie_request(
            "GET",
            &format!("/api/v1/workspaces/{}", setup.0),
            &member.1,
        ))
        .await
        .unwrap();
    assert_eq!(suspended.status(), StatusCode::UNAUTHORIZED);

    let deleted = app
        .clone()
        .oneshot(cookie_request(
            "DELETE",
            &format!("/api/v1/workspaces/{}?expected_version=1", setup.0),
            &admin.1,
        ))
        .await
        .unwrap();
    assert_eq!(deleted.status(), StatusCode::NO_CONTENT);
    let trash = app
        .clone()
        .oneshot(cookie_request("GET", "/api/v1/workspaces/trash", &admin.1))
        .await
        .unwrap();
    assert_eq!(response_json(trash).await[0]["id"], setup.0);
    let restored = app
        .oneshot(json_request(
            "POST",
            &format!("/api/v1/workspaces/{}/restore", setup.0),
            &admin.1,
            json!({"expected_version": 2}),
        ))
        .await
        .unwrap();
    assert_eq!(restored.status(), StatusCode::NO_CONTENT);
}

#[tokio::test]
async fn malformed_workspace_dtos_use_problem_details() {
    let database = TestDatabase::new().await.unwrap();
    let identity = Arc::new(IdentityRepository::new((*database).clone()));
    let setup = setup_owner(&identity).await;
    let owner_cookie = format!("__Host-orbit_session={}", setup.1);
    let app = workspace_router(WorkspaceState::new(
        identity,
        "https://orbit.test".to_owned(),
        CookieMode::secure(),
    ));

    let malformed_query = app
        .clone()
        .oneshot(cookie_request(
            "GET",
            &format!("/api/v1/workspaces/{}/members?limit=not-a-number", setup.0),
            &owner_cookie,
        ))
        .await
        .unwrap();
    assert_eq!(malformed_query.status(), StatusCode::BAD_REQUEST);
    assert_eq!(
        malformed_query.headers()[header::CONTENT_TYPE],
        "application/problem+json"
    );
    assert_eq!(
        response_json(malformed_query).await["code"],
        "invalid_request"
    );

    let unknown_field = app
        .oneshot(json_request(
            "POST",
            "/api/v1/workspaces",
            &owner_cookie,
            json!({"name": "Nope", "unexpected": true}),
        ))
        .await
        .unwrap();
    assert_eq!(unknown_field.status(), StatusCode::BAD_REQUEST);
    assert_eq!(
        response_json(unknown_field).await["code"],
        "invalid_request"
    );
}

#[tokio::test]
async fn invited_new_account_registration_is_atomic_and_creates_a_session() {
    let database = TestDatabase::new().await.unwrap();
    let identity = Arc::new(IdentityRepository::new((*database).clone()));
    let setup = setup_owner(&identity).await;
    let owner_cookie = format!("__Host-orbit_session={}", setup.1);
    let app = workspace_router(WorkspaceState::new(
        identity,
        "https://orbit.test".to_owned(),
        CookieMode::secure(),
    ));
    let invitation =
        create_invitation(&app, &setup.0, &owner_cookie, "new@example.com", "member").await;
    let token = invitation["url"]
        .as_str()
        .unwrap()
        .split("token=")
        .nth(1)
        .unwrap();

    let accepted = app
        .clone()
        .oneshot(json_request_without_cookie(
            "POST",
            "/api/v1/workspaces/invitations/accept",
            json!({
                "token": token,
                "email": "NEW@example.com",
                "display_name": "New User",
                "password": "long enough passphrase"
            }),
        ))
        .await
        .unwrap();
    assert_eq!(accepted.status(), StatusCode::CREATED);
    let cookie = accepted.headers()[header::SET_COOKIE]
        .to_str()
        .unwrap()
        .to_owned();
    assert!(cookie.starts_with("__Host-orbit_session="));
    let max_age = cookie
        .split(';')
        .map(str::trim)
        .find_map(|part| part.strip_prefix("Max-Age="))
        .unwrap()
        .parse::<u64>()
        .unwrap();
    let ninety_days = 90 * 24 * 60 * 60;
    assert!((ninety_days - 60..=ninety_days).contains(&max_age));
    let accepted = response_json(accepted).await;
    assert_eq!(accepted["created"], true);
    assert_eq!(accepted["email_verified"], false);
    let stored: (String, Option<i64>) =
        sqlx::query_as("SELECT password_hash, email_verified_at FROM users WHERE normalized_email = 'new@example.com'")
            .fetch_one(database.pool())
            .await
            .unwrap();
    assert_ne!(stored.0, "long enough passphrase");
    assert_eq!(stored.1, None);
    let me = app
        .oneshot(cookie_request("GET", "/api/v1/workspaces", &cookie))
        .await
        .unwrap();
    assert_eq!(me.status(), StatusCode::OK);
}

#[tokio::test]
async fn invited_registration_rolls_back_account_membership_and_token_when_session_fails() {
    let database = TestDatabase::new().await.unwrap();
    let identity = Arc::new(IdentityRepository::new((*database).clone()));
    let setup = setup_owner(&identity).await;
    let owner_cookie = format!("__Host-orbit_session={}", setup.1);
    let app = workspace_router(WorkspaceState::new(
        identity,
        "https://orbit.test".to_owned(),
        CookieMode::secure(),
    ));
    let invitation = create_invitation(
        &app,
        &setup.0,
        &owner_cookie,
        "rollback@example.com",
        "member",
    )
    .await;
    let token = invitation["url"]
        .as_str()
        .unwrap()
        .split("token=")
        .nth(1)
        .unwrap();
    fail_inserts(
        &database,
        "fail_invited_session",
        "sessions",
        "1 = 1",
        "fail",
    )
    .await;
    let failed = app
        .oneshot(json_request_without_cookie(
            "POST",
            "/api/v1/workspaces/invitations/accept",
            json!({
                "token": token,
                "email": "rollback@example.com",
                "display_name": "Rollback",
                "password": "long enough passphrase"
            }),
        ))
        .await
        .unwrap();
    assert_eq!(failed.status(), StatusCode::INTERNAL_SERVER_ERROR);
    let users: i64 = sqlx::query_scalar(
        "SELECT COUNT(*) FROM users WHERE normalized_email = 'rollback@example.com'",
    )
    .fetch_one(database.pool())
    .await
    .unwrap();
    let accepted: Option<i64> = sqlx::query_scalar(
        "SELECT accepted_at FROM workspace_invitations WHERE normalized_email = 'rollback@example.com'",
    )
    .fetch_one(database.pool())
    .await
    .unwrap();
    assert_eq!(users, 0);
    assert_eq!(accepted, None);
}

#[tokio::test]
async fn ordinary_workspace_creation_installs_the_default_project_and_workflow() {
    let database = TestDatabase::new().await.unwrap();
    let identity = Arc::new(IdentityRepository::new((*database).clone()));
    let setup = setup_owner(&identity).await;
    let owner_cookie = format!("__Host-orbit_session={}", setup.1);
    let app = workspace_router(WorkspaceState::new(
        identity,
        "https://orbit.test".to_owned(),
        CookieMode::secure(),
    ));
    let created = app
        .oneshot(json_request(
            "POST",
            "/api/v1/workspaces",
            &owner_cookie,
            json!({"name": "Production"}),
        ))
        .await
        .unwrap();
    assert_eq!(created.status(), StatusCode::CREATED);
    let workspace_id = response_json(created).await["id"]
        .as_str()
        .unwrap()
        .to_owned();
    let projects: i64 = sqlx::query_scalar("SELECT COUNT(*) FROM projects WHERE workspace_id = $1")
        .bind(&workspace_id)
        .fetch_one(database.pool())
        .await
        .unwrap();
    let statuses: Vec<String> = sqlx::query_scalar(
        "SELECT name FROM task_statuses WHERE workspace_id = $1 ORDER BY position",
    )
    .bind(&workspace_id)
    .fetch_all(database.pool())
    .await
    .unwrap();
    assert_eq!(projects, 1);
    assert_eq!(
        statuses,
        [
            "Backlog",
            "Todo",
            "In Progress",
            "Done",
            "Cancelled",
            "Duplicate"
        ]
    );
}

#[tokio::test]
async fn stale_workspace_versions_return_refresh_metadata_without_mutation() {
    let database = TestDatabase::new().await.unwrap();
    let identity = Arc::new(IdentityRepository::new((*database).clone()));
    let setup = setup_owner(&identity).await;
    let owner_cookie = format!("__Host-orbit_session={}", setup.1);
    let app = workspace_router(WorkspaceState::new(
        identity,
        "https://orbit.test".to_owned(),
        CookieMode::secure(),
    ));

    let renamed = app
        .clone()
        .oneshot(json_request(
            "PATCH",
            &format!("/api/v1/workspaces/{}", setup.0),
            &owner_cookie,
            json!({"name": "Fresh", "expected_version": 0}),
        ))
        .await
        .unwrap();
    assert_eq!(renamed.status(), StatusCode::OK);
    assert_eq!(response_json(renamed).await["version"], 1);

    let stale = app
        .clone()
        .oneshot(json_request(
            "PATCH",
            &format!("/api/v1/workspaces/{}", setup.0),
            &owner_cookie,
            json!({"name": "Lost update", "expected_version": 0}),
        ))
        .await
        .unwrap();
    assert_eq!(stale.status(), StatusCode::CONFLICT);
    let stale = response_json(stale).await;
    assert_eq!(stale["code"], "conflict");
    assert_eq!(stale["conflict"]["current_version"], 1);
    assert_eq!(
        stale["conflict"]["refresh"],
        format!("/api/v1/workspaces/{}", setup.0)
    );
    let name: String = sqlx::query_scalar("SELECT name FROM workspaces WHERE id = $1")
        .bind(&setup.0)
        .fetch_one(database.pool())
        .await
        .unwrap();
    assert_eq!(name, "Fresh");

    let member = create_user(
        &database,
        &Arc::new(IdentityRepository::new((*database).clone())),
        "stale-member@example.com",
        "Stale Member",
    )
    .await;
    invite_and_accept(
        &app,
        &setup.0,
        &owner_cookie,
        "stale-member@example.com",
        "member",
        &member.1,
    )
    .await;
    let members = response_json(
        app.clone()
            .oneshot(cookie_request(
                "GET",
                &format!("/api/v1/workspaces/{}/members", setup.0),
                &owner_cookie,
            ))
            .await
            .unwrap(),
    )
    .await;
    let membership_id = members["items"]
        .as_array()
        .unwrap()
        .iter()
        .find(|item| item["user_id"] == member.0.to_string())
        .unwrap()["id"]
        .as_str()
        .unwrap();
    assert_eq!(
        app.clone()
            .oneshot(json_request(
                "PATCH",
                &format!("/api/v1/workspaces/{}/members/{membership_id}", setup.0),
                &owner_cookie,
                json!({"role": "admin", "expected_version": 0}),
            ))
            .await
            .unwrap()
            .status(),
        StatusCode::NO_CONTENT
    );
    let stale_role = app
        .clone()
        .oneshot(json_request(
            "PATCH",
            &format!("/api/v1/workspaces/{}/members/{membership_id}", setup.0),
            &owner_cookie,
            json!({"role": "member", "expected_version": 0}),
        ))
        .await
        .unwrap();
    assert_eq!(stale_role.status(), StatusCode::CONFLICT);
    assert_eq!(
        response_json(stale_role).await["conflict"]["current_version"],
        1
    );

    let stale_delete = app
        .oneshot(cookie_request(
            "DELETE",
            &format!("/api/v1/workspaces/{}?expected_version=0", setup.0),
            &owner_cookie,
        ))
        .await
        .unwrap();
    assert_eq!(stale_delete.status(), StatusCode::CONFLICT);
}

#[tokio::test]
async fn owner_constraint_and_durable_retention_bound_workspace_trash() {
    let database = TestDatabase::new().await.unwrap();
    let identity = Arc::new(IdentityRepository::new((*database).clone()));
    let setup = setup_owner(&identity).await;
    let owner_cookie = format!("__Host-orbit_session={}", setup.1);
    let app = workspace_router(WorkspaceState::new(
        identity,
        "https://orbit.test".to_owned(),
        CookieMode::secure(),
    ));

    let owner_membership: String =
        sqlx::query_scalar("SELECT owner_membership_id FROM workspaces WHERE id = $1")
            .bind(&setup.0)
            .fetch_one(database.pool())
            .await
            .unwrap();
    assert!(
        sqlx::query("DELETE FROM memberships WHERE id = $1")
            .bind(&owner_membership)
            .execute(database.pool())
            .await
            .is_err()
    );
    assert!(
        sqlx::query("UPDATE memberships SET role = 'admin' WHERE id = $1")
            .bind(&owner_membership)
            .execute(database.pool())
            .await
            .is_err()
    );
    let owner_user: String = sqlx::query_scalar("SELECT user_id FROM memberships WHERE id = $1")
        .bind(&owner_membership)
        .fetch_one(database.pool())
        .await
        .unwrap();
    assert!(
        sqlx::query("DELETE FROM users WHERE id = $1")
            .bind(&owner_user)
            .execute(database.pool())
            .await
            .is_err()
    );

    let deleted = app
        .clone()
        .oneshot(cookie_request(
            "DELETE",
            &format!("/api/v1/workspaces/{}?expected_version=0", setup.0),
            &owner_cookie,
        ))
        .await
        .unwrap();
    assert_eq!(deleted.status(), StatusCode::NO_CONTENT);
    let old = TimestampMillis::now().as_millis() - 31 * 24 * 60 * 60 * 1_000;
    sqlx::query("UPDATE workspaces SET deleted_at = $1 WHERE id = $2")
        .bind(old)
        .bind(&setup.0)
        .execute(database.pool())
        .await
        .unwrap();
    let blob_id = Id::new_v7();
    let attachment_root = std::env::temp_dir().join(format!("orbit-retention-{}", Id::new_v7()));
    let blob_path = attachment_root.join(format!("blobs/{}/purge", setup.0));
    let temporary_path = attachment_root.join("temporary/upload-purge");
    std::fs::create_dir_all(blob_path.parent().unwrap()).unwrap();
    std::fs::create_dir_all(temporary_path.parent().unwrap()).unwrap();
    std::fs::write(&blob_path, b"x").unwrap();
    std::fs::write(&temporary_path, b"x").unwrap();
    sqlx::query(
        "INSERT INTO attachment_blobs (id, workspace_id, sha256, byte_size, storage_key, created_at, quarantine_until) \
         VALUES ($1, $2, 'purge-sha', 1, $3, $4, $5)",
    )
    .bind(blob_id.to_string())
    .bind(&setup.0)
    .bind(format!("blobs/{}/purge", setup.0))
    .bind(old)
    .bind(old)
    .execute(database.pool())
    .await
    .unwrap();
    sqlx::query(
        "INSERT INTO attachment_references (id, workspace_id, task_id, owner_id, blob_id, display_name, media_type, byte_size, created_at) \
         VALUES ($1, $2, $3, $4, $5, 'purge.txt', 'text/plain', 1, $6)",
    )
    .bind(Id::new_v7().to_string())
    .bind(&setup.0)
    .bind(Id::new_v7().to_string())
    .bind(owner_membership.clone())
    .bind(blob_id.to_string())
    .bind(old)
    .execute(database.pool())
    .await
    .unwrap();
    sqlx::query(
        "INSERT INTO pending_uploads (id, workspace_id, user_id, temporary_path, original_name, media_type, byte_size, state, created_at, expires_at) \
         VALUES ($1, $2, $3, $4, 'pending.txt', 'text/plain', 1, 'staged', $5, $6)",
    )
    .bind(Id::new_v7().to_string())
    .bind(&setup.0)
    .bind(owner_user.clone())
    .bind(temporary_path.to_string_lossy().as_ref())
    .bind(old)
    .bind(old)
    .execute(database.pool())
    .await
    .unwrap();
    let trash = app
        .clone()
        .oneshot(cookie_request(
            "GET",
            "/api/v1/workspaces/trash",
            &owner_cookie,
        ))
        .await
        .unwrap();
    assert!(response_json(trash).await.as_array().unwrap().is_empty());
    let restore = app
        .oneshot(json_request(
            "POST",
            &format!("/api/v1/workspaces/{}/restore", setup.0),
            &owner_cookie,
            json!({"expected_version": 1}),
        ))
        .await
        .unwrap();
    assert_eq!(restore.status(), StatusCode::NOT_FOUND);

    let repository = WorkspaceRepository::with_blob_store(
        (*database).clone(),
        Arc::new(LocalBlobStore::new(&attachment_root)),
    );
    sqlx::query(
        "INSERT INTO audit_events (id, workspace_id, actor_id, action, outcome, resource_type, \
         request_id, metadata_json, occurred_at) VALUES ($1, NULL, NULL, 'old.event', 'success', \
         'installation', 'old', '{}', $2)",
    )
    .bind(Id::new_v7().to_string())
    .bind(TimestampMillis::now().as_millis() - 366 * 24 * 60 * 60 * 1_000)
    .execute(database.pool())
    .await
    .unwrap();
    let job_id = repository
        .enqueue_retention(TimestampMillis::now())
        .await
        .unwrap();
    let shutdown = tokio_util::sync::CancellationToken::new();
    let worker = repository
        .retention_worker(
            orbit_platform::WorkerConfig::new(1)
                .unwrap()
                .with_poll_interval(std::time::Duration::from_millis(1)),
        )
        .unwrap();
    let worker_shutdown = shutdown.clone();
    let worker_task = tokio::spawn(async move { worker.run(worker_shutdown).await });
    let job = orbit_platform::JobStore::new((*database).clone())
        .get(job_id)
        .await
        .unwrap()
        .unwrap();
    assert_eq!(job.kind.name(), "workspace.retention");
    let durable_summary = loop {
        if let Some(summary) = sqlx::query_as::<_, (i64, i64)>(
            "SELECT workspaces_purged, audit_events_purged FROM maintenance_summaries \
             ORDER BY occurred_at DESC LIMIT 1",
        )
        .fetch_optional(database.pool())
        .await
        .unwrap()
        {
            break summary;
        }
        tokio::task::yield_now().await;
    };
    shutdown.cancel();
    worker_task.await.unwrap().unwrap();
    assert_eq!(durable_summary, (1, 1));
    for table in [
        "attachment_references",
        "attachment_blobs",
        "pending_uploads",
    ] {
        let count: i64 =
            sqlx::query_scalar(sqlx::AssertSqlSafe(format!("SELECT COUNT(*) FROM {table}")))
                .fetch_one(database.pool())
                .await
                .unwrap();
        assert_eq!(count, 0, "{table} was not purged");
    }
    assert_eq!(
        sqlx::query_scalar::<_, i64>("SELECT COUNT(*) FROM attachment_file_deletions")
            .fetch_one(database.pool())
            .await
            .unwrap(),
        0
    );
    assert!(!blob_path.exists());
    assert!(!temporary_path.exists());
    let _ = std::fs::remove_dir_all(attachment_root);
}

#[tokio::test]
async fn concurrent_ownership_transfers_leave_one_database_backed_owner() {
    let database = TestDatabase::new().await.unwrap();
    let identity = Arc::new(IdentityRepository::new((*database).clone()));
    let setup = setup_owner(&identity).await;
    let first = create_user(&database, &identity, "owner-a@example.com", "Owner A").await;
    let second = create_user(&database, &identity, "owner-b@example.com", "Owner B").await;
    let workspace_id: Id = setup.0.parse().unwrap();
    let actor_id: Id = sqlx::query_scalar::<_, String>(
        "SELECT user_id FROM memberships WHERE workspace_id = $1 AND role = 'owner'",
    )
    .bind(&setup.0)
    .fetch_one(database.pool())
    .await
    .unwrap()
    .parse()
    .unwrap();
    let now = TimestampMillis::now();
    let first_membership = Id::new_v7();
    let second_membership = Id::new_v7();
    for (membership_id, user_id) in [(first_membership, first.0), (second_membership, second.0)] {
        sqlx::query(
            "INSERT INTO memberships (id, workspace_id, user_id, role, version, created_at, updated_at) \
             VALUES ($1, $2, $3, 'admin', 0, $4, $5)",
        )
        .bind(membership_id.to_string())
        .bind(&setup.0)
        .bind(user_id.to_string())
        .bind(now.as_millis())
        .bind(now.as_millis())
        .execute(database.pool())
        .await
        .unwrap();
    }
    let repository = WorkspaceRepository::new((*database).clone());
    let left = repository.clone();
    let right = repository.clone();
    let (left, right) = tokio::join!(
        left.transfer_ownership(workspace_id, first_membership, actor_id, 0, 0, "left", now,),
        right.transfer_ownership(
            workspace_id,
            second_membership,
            actor_id,
            0,
            0,
            "right",
            now,
        )
    );
    assert_eq!(usize::from(left.is_ok()) + usize::from(right.is_ok()), 1);
    let owners: i64 = sqlx::query_scalar(
        "SELECT COUNT(*) FROM memberships WHERE workspace_id = $1 AND role = 'owner'",
    )
    .bind(&setup.0)
    .fetch_one(database.pool())
    .await
    .unwrap();
    let linked_owner_role: String = sqlx::query_scalar(
        "SELECT memberships.role FROM workspaces JOIN memberships \
         ON memberships.id = workspaces.owner_membership_id WHERE workspaces.id = $1",
    )
    .bind(&setup.0)
    .fetch_one(database.pool())
    .await
    .unwrap();
    assert_eq!(owners, 1);
    assert_eq!(linked_owner_role, "owner");
}

#[tokio::test]
async fn invitation_expiry_smtp_provenance_and_concurrent_resend_are_enforced() {
    let database = TestDatabase::new().await.unwrap();
    let identity = Arc::new(IdentityRepository::new((*database).clone()));
    let setup = setup_owner(&identity).await;
    let owner_id: Id = sqlx::query_scalar::<_, String>(
        "SELECT user_id FROM memberships WHERE workspace_id = $1 AND role = 'owner'",
    )
    .bind(&setup.0)
    .fetch_one(database.pool())
    .await
    .unwrap()
    .parse()
    .unwrap();
    let smtp_user = create_user(&database, &identity, "smtp@example.com", "SMTP").await;
    let expired_user = create_user(&database, &identity, "expired@example.com", "Expired").await;
    let resend_user = create_user(&database, &identity, "resend@example.com", "Resend").await;
    let repository = WorkspaceRepository::new((*database).clone());
    let workspace_id = setup.0.parse().unwrap();
    let now = TimestampMillis::now();
    let smtp = repository
        .invite(
            workspace_id,
            owner_id,
            "smtp@example.com".to_owned(),
            orbit_domain::WorkspaceRole::Member,
            &[],
            orbit_server::repositories::workspaces::InvitationDelivery::Smtp,
            "smtp",
            now,
        )
        .await
        .unwrap();
    assert_eq!(
        smtp.invitation.expires_at.as_millis() - now.as_millis(),
        7 * 24 * 60 * 60 * 1_000
    );
    assert!(!format!("{smtp:?}").contains(&smtp.token));
    let accepted = repository
        .accept_invitation(&smtp.token, smtp_user.0, "SMTP@example.com", "accept", now)
        .await
        .unwrap();
    assert!(accepted.email_verified);

    let expired = repository
        .invite(
            workspace_id,
            owner_id,
            "expired@example.com".to_owned(),
            orbit_domain::WorkspaceRole::Member,
            &[],
            orbit_server::repositories::workspaces::InvitationDelivery::Manual,
            "expired",
            now,
        )
        .await
        .unwrap();
    assert!(
        repository
            .accept_invitation(
                &expired.token,
                expired_user.0,
                "expired@example.com",
                "expired",
                expired.invitation.expires_at,
            )
            .await
            .is_err()
    );

    let first_repository = repository.clone();
    let second_repository = repository.clone();
    let first = tokio::spawn(async move {
        first_repository
            .invite(
                workspace_id,
                owner_id,
                "resend@example.com".to_owned(),
                orbit_domain::WorkspaceRole::Member,
                &[],
                orbit_server::repositories::workspaces::InvitationDelivery::Manual,
                "first",
                now,
            )
            .await
            .unwrap()
    });
    let second = tokio::spawn(async move {
        second_repository
            .invite(
                workspace_id,
                owner_id,
                "RESEND@example.com".to_owned(),
                orbit_domain::WorkspaceRole::Member,
                &[],
                orbit_server::repositories::workspaces::InvitationDelivery::Manual,
                "second",
                now,
            )
            .await
            .unwrap()
    });
    let first = first.await.unwrap();
    let second = second.await.unwrap();
    let pending: i64 = sqlx::query_scalar(
        "SELECT COUNT(*) FROM workspace_invitations WHERE workspace_id = $1 AND normalized_email = \
         'resend@example.com' AND accepted_at IS NULL AND revoked_at IS NULL AND replaced_at IS NULL",
    )
    .bind(&setup.0)
    .fetch_one(database.pool())
    .await
    .unwrap();
    assert_eq!(pending, 1);
    let results = [first.token, second.token];
    let mut successes = 0;
    for token in results {
        if repository
            .accept_invitation(&token, resend_user.0, "resend@example.com", "resend", now)
            .await
            .is_ok()
        {
            successes += 1;
        }
    }
    assert_eq!(successes, 1);
}

#[tokio::test]
async fn failed_security_actions_are_audited_and_global_audit_is_admin_only() {
    let database = TestDatabase::new().await.unwrap();
    let identity = Arc::new(IdentityRepository::new((*database).clone()));
    let setup = setup_owner(&identity).await;
    let owner_cookie = format!("__Host-orbit_session={}", setup.1);
    let outsider = create_user(
        &database,
        &identity,
        "audit-outsider@example.com",
        "Outsider",
    )
    .await;
    let app = workspace_router(WorkspaceState::new(
        identity,
        "https://orbit.test".to_owned(),
        CookieMode::secure(),
    ));
    let invitation = create_invitation(
        &app,
        &setup.0,
        &owner_cookie,
        "audit-recipient@example.com",
        "member",
    )
    .await;
    let mismatch = accept_url(&app, &outsider.1, invitation["url"].as_str().unwrap()).await;
    assert_eq!(mismatch.status(), StatusCode::FORBIDDEN);
    let outsider_invitation = create_invitation(
        &app,
        &setup.0,
        &owner_cookie,
        "audit-outsider@example.com",
        "member",
    )
    .await;
    assert_eq!(
        accept_url(
            &app,
            &outsider.1,
            outsider_invitation["url"].as_str().unwrap()
        )
        .await
        .status(),
        StatusCode::OK
    );
    let delete_denied = app
        .clone()
        .oneshot(cookie_request(
            "DELETE",
            &format!("/api/v1/workspaces/{}?expected_version=0", setup.0),
            &outsider.1,
        ))
        .await
        .unwrap();
    assert_eq!(delete_denied.status(), StatusCode::FORBIDDEN);
    let owner_invite_denied = app
        .clone()
        .oneshot(json_request(
            "POST",
            &format!("/api/v1/workspaces/{}/invitations", setup.0),
            &owner_cookie,
            json!({"email":"owner-role@example.com","role":"owner","delivery":"manual"}),
        ))
        .await
        .unwrap();
    assert_eq!(owner_invite_denied.status(), StatusCode::FORBIDDEN);

    let denied = app
        .clone()
        .oneshot(json_request(
            "POST",
            &format!("/api/v1/admin/users/{}/suspension", setup.0),
            &outsider.1,
            json!({"suspended": true}),
        ))
        .await
        .unwrap();
    assert_eq!(denied.status(), StatusCode::FORBIDDEN);
    let global_forbidden = app
        .clone()
        .oneshot(cookie_request("GET", "/api/v1/admin/audit", &outsider.1))
        .await
        .unwrap();
    assert_eq!(global_forbidden.status(), StatusCode::FORBIDDEN);
    let global = app
        .clone()
        .oneshot(cookie_request("GET", "/api/v1/admin/audit", &owner_cookie))
        .await
        .unwrap();
    assert_eq!(global.status(), StatusCode::OK);
    let global = response_json(global).await;
    assert!(global["items"].as_array().unwrap().iter().any(|event| {
        event["action"] == "account.suspension_denied" && event["outcome"] == "failure"
    }));
    assert!(global["items"].as_array().unwrap().iter().any(|event| {
        event["action"] == "invitation.accept_failed" && event["outcome"] == "failure"
    }));
    assert!(global["items"].as_array().unwrap().iter().any(|event| {
        event["action"] == "workspace.delete_denied" && event["outcome"] == "failure"
    }));
    assert!(global["items"].as_array().unwrap().iter().any(|event| {
        event["action"] == "invitation.create_denied" && event["outcome"] == "failure"
    }));
    let export = app
        .oneshot(cookie_request(
            "GET",
            "/api/v1/admin/audit/export",
            &owner_cookie,
        ))
        .await
        .unwrap();
    assert_eq!(export.status(), StatusCode::OK);
    assert_eq!(
        export.headers()[header::CONTENT_TYPE],
        "text/csv; charset=utf-8"
    );
}

#[tokio::test]
async fn only_the_root_user_chooses_admins_and_admins_cannot_touch_root_or_each_other() {
    let database = TestDatabase::new().await.unwrap();
    let identity = Arc::new(IdentityRepository::new((*database).clone()));
    let setup = setup_owner(&identity).await;
    let root_cookie = format!("__Host-orbit_session={}", setup.1);
    let admin = create_user(&database, &identity, "admin@example.com", "Admin").await;
    let second = create_user(&database, &identity, "second@example.com", "Second").await;
    let member = create_user(&database, &identity, "member@example.com", "Member").await;
    let app = workspace_router(WorkspaceState::new(
        Arc::clone(&identity),
        "https://orbit.test".to_owned(),
        CookieMode::secure(),
    ));
    let send = |method: &str, uri: String, cookie: &str, body: Value| {
        let app = app.clone();
        let request = json_request(method, &uri, cookie, body);
        async move {
            let response = app.oneshot(request).await.unwrap();
            let status = response.status();
            let bytes = to_bytes(response.into_body(), usize::MAX).await.unwrap();
            (
                status,
                serde_json::from_slice::<Value>(&bytes).unwrap_or(Value::Null),
            )
        }
    };
    let make_admin = |id: &str, admin: bool| {
        (
            format!("/api/v1/admin/users/{id}/admin"),
            json!({"admin": admin}),
        )
    };
    let suspend = |id: &str| {
        (
            format!("/api/v1/admin/users/{id}/suspension"),
            json!({"suspended": true}),
        )
    };
    let (admin_id, second_id, member_id) = (
        admin.0.to_string(),
        second.0.to_string(),
        member.0.to_string(),
    );
    let users = send(
        "GET",
        "/api/v1/admin/users".to_owned(),
        &root_cookie,
        json!(null),
    )
    .await
    .1;
    let root_id = users["items"][0]["id"].as_str().unwrap().to_owned();
    assert_eq!(users["items"][0]["root"], true);
    assert_eq!(users["items"][0]["admin"], true);

    // Members cannot choose admins; the root user can.
    let (uri, body) = make_admin(&admin_id, true);
    assert_eq!(
        send("PUT", uri.clone(), &member.1, body.clone()).await.0,
        StatusCode::FORBIDDEN
    );
    assert_eq!(
        send("PUT", uri, &root_cookie, body).await.0,
        StatusCode::NO_CONTENT
    );
    let (uri, body) = make_admin(&second_id, true);
    assert_eq!(
        send("PUT", uri, &root_cookie, body).await.0,
        StatusCode::NO_CONTENT
    );
    let users = send(
        "GET",
        "/api/v1/admin/users".to_owned(),
        &admin.1,
        json!(null),
    )
    .await;
    assert_eq!(users.0, StatusCode::OK);
    assert_eq!(users.1["items"][1]["admin"], true);
    assert_eq!(users.1["items"][1]["root"], false);

    // An admin cannot choose admins, nor suspend or reset root or another admin, but manages members.
    let (uri, body) = make_admin(&member_id, true);
    let (status, problem) = send("PUT", uri, &admin.1, body).await;
    assert_eq!(status, StatusCode::FORBIDDEN);
    assert_eq!(problem["code"], "root_required");
    let (uri, body) = suspend(&root_id);
    assert_eq!(
        send("POST", uri, &admin.1, body).await.1["code"],
        "root_account"
    );
    let (uri, body) = suspend(&second_id);
    assert_eq!(
        send("POST", uri, &admin.1, body).await.1["code"],
        "root_account"
    );
    let link = format!("/api/v1/admin/users/{second_id}/recovery-link");
    assert_eq!(
        send("POST", link, &admin.1, json!({})).await.1["code"],
        "root_account"
    );
    let link = format!("/api/v1/admin/users/{member_id}/recovery-link");
    assert_eq!(
        send("POST", link, &admin.1, json!({})).await.0,
        StatusCode::CREATED
    );
    let (uri, body) = suspend(&member_id);
    assert_eq!(
        send("POST", uri, &admin.1, body).await.0,
        StatusCode::NO_CONTENT
    );

    // Root cannot be demoted; a removed admin loses Admin at once.
    let (uri, body) = make_admin(&root_id, false);
    assert_eq!(
        send("PUT", uri, &root_cookie, body).await.1["code"],
        "root_account"
    );
    let (uri, body) = make_admin(&second_id, false);
    assert_eq!(
        send("PUT", uri, &root_cookie, body).await.0,
        StatusCode::NO_CONTENT
    );
    let denied = send(
        "GET",
        "/api/v1/admin/users".to_owned(),
        &second.1,
        json!(null),
    )
    .await;
    assert_eq!(denied.0, StatusCode::FORBIDDEN);
    // A suspended account cannot become an admin.
    let (uri, body) = make_admin(&member_id, true);
    assert_eq!(
        send("PUT", uri, &root_cookie, body).await.1["code"],
        "account_suspended"
    );
}

#[tokio::test]
async fn admins_list_accounts_and_issue_recovery_links() {
    let database = TestDatabase::new().await.unwrap();
    let identity = Arc::new(IdentityRepository::new((*database).clone()));
    let setup = setup_owner(&identity).await;
    let root_cookie = format!("__Host-orbit_session={}", setup.1);
    let member = create_user(&database, &identity, "member@example.com", "Member").await;
    let app = workspace_router(WorkspaceState::new(
        Arc::clone(&identity),
        "https://orbit.test".to_owned(),
        CookieMode::secure(),
    ));
    let post = |uri: String, cookie: &str| json_request("POST", &uri, cookie, json!({}));

    let forbidden = app
        .clone()
        .oneshot(cookie_request("GET", "/api/v1/admin/users", &member.1))
        .await
        .unwrap();
    assert_eq!(forbidden.status(), StatusCode::FORBIDDEN);
    let users = app
        .clone()
        .oneshot(cookie_request("GET", "/api/v1/admin/users", &root_cookie))
        .await
        .unwrap();
    assert_eq!(users.status(), StatusCode::OK);
    let users = response_json(users).await;
    let items = users["items"].as_array().unwrap();
    assert_eq!(items.len(), 2);
    assert_eq!(items[0]["email"], "owner@example.com");
    assert_eq!(items[0]["root"], true);
    assert_eq!(items[0]["workspace_count"], 1);
    assert!(items[0]["last_active_at"].is_string());
    assert_eq!(items[1]["id"], member.0.to_string());
    assert_eq!(items[1]["root"], false);
    assert_eq!(items[1]["suspended"], false);
    assert_eq!(items[1]["workspace_count"], 0);
    let root_id = items[0]["id"].as_str().unwrap().to_owned();

    let link_uri = |id: &str| format!("/api/v1/admin/users/{id}/recovery-link");
    let not_root = app
        .clone()
        .oneshot(post(link_uri(&root_id), &member.1))
        .await
        .unwrap();
    assert_eq!(not_root.status(), StatusCode::FORBIDDEN);
    let own = app
        .clone()
        .oneshot(post(link_uri(&root_id), &root_cookie))
        .await
        .unwrap();
    assert_eq!(own.status(), StatusCode::CONFLICT);
    assert_eq!(response_json(own).await["code"], "own_account");
    let unknown = app
        .clone()
        .oneshot(post(link_uri(&Id::new_v7().to_string()), &root_cookie))
        .await
        .unwrap();
    assert_eq!(unknown.status(), StatusCode::NOT_FOUND);

    let link = app
        .clone()
        .oneshot(post(link_uri(&member.0.to_string()), &root_cookie))
        .await
        .unwrap();
    assert_eq!(link.status(), StatusCode::CREATED);
    let link = response_json(link).await;
    let token = link["url"]
        .as_str()
        .unwrap()
        .strip_prefix("https://orbit.test/recovery?token=")
        .unwrap();
    assert!(
        identity
            .recovery_token_valid(token, TimestampMillis::now())
            .await
            .unwrap()
    );

    let suspend_root = app
        .clone()
        .oneshot(json_request(
            "POST",
            &format!("/api/v1/admin/users/{root_id}/suspension"),
            &root_cookie,
            json!({"suspended": true}),
        ))
        .await
        .unwrap();
    assert_eq!(suspend_root.status(), StatusCode::CONFLICT);
    assert_eq!(response_json(suspend_root).await["code"], "root_account");
    let suspend_member = app
        .clone()
        .oneshot(json_request(
            "POST",
            &format!("/api/v1/admin/users/{}/suspension", member.0),
            &root_cookie,
            json!({"suspended": true}),
        ))
        .await
        .unwrap();
    assert_eq!(suspend_member.status(), StatusCode::NO_CONTENT);
    let suspended = app
        .clone()
        .oneshot(post(link_uri(&member.0.to_string()), &root_cookie))
        .await
        .unwrap();
    assert_eq!(suspended.status(), StatusCode::CONFLICT);
    assert_eq!(response_json(suspended).await["code"], "account_suspended");

    let audit = app
        .oneshot(cookie_request(
            "GET",
            "/api/v1/admin/audit?action=recovery.requested",
            &root_cookie,
        ))
        .await
        .unwrap();
    let audit = response_json(audit).await;
    let events = audit["items"].as_array().unwrap();
    assert_eq!(events.len(), 1);
    assert_eq!(events[0]["actor_id"], root_id);
    assert_eq!(events[0]["resource_id"], member.0.to_string());
}

#[tokio::test]
async fn owner_pointer_cannot_reference_another_workspaces_membership_on_insert() {
    let database = TestDatabase::new().await.unwrap();
    let identity = Arc::new(IdentityRepository::new((*database).clone()));
    let setup = setup_owner(&identity).await;
    let member = create_user(&database, &identity, "pointer-member@example.com", "Member").await;
    let membership_id = Id::new_v7();
    let now = TimestampMillis::now().as_millis();
    sqlx::query(
        "INSERT INTO memberships (id, workspace_id, user_id, role, version, created_at, updated_at) \
         VALUES ($1, $2, $3, 'admin', 0, $4, $5)",
    )
    .bind(membership_id.to_string())
    .bind(&setup.0)
    .bind(member.0.to_string())
    .bind(now)
    .bind(now)
    .execute(database.pool())
    .await
    .unwrap();

    let result = sqlx::query(
        "INSERT INTO workspaces (id, name, version, owner_membership_id, created_at, updated_at) \
         VALUES ($1, 'Bypass', 0, $2, $3, $4)",
    )
    .bind(Id::new_v7().to_string())
    .bind(membership_id.to_string())
    .bind(now)
    .bind(now)
    .execute(database.pool())
    .await;

    assert!(result.is_err());
}

#[tokio::test]
async fn invalid_invitation_is_rejected_before_password_validation_and_is_summarized() {
    let database = TestDatabase::new().await.unwrap();
    let identity = Arc::new(IdentityRepository::new((*database).clone()));
    setup_owner(&identity).await;
    let app = workspace_router(WorkspaceState::new(
        identity,
        "https://orbit.test".to_owned(),
        CookieMode::secure(),
    ));

    let response = app
        .clone()
        .oneshot(json_request_without_cookie(
            "POST",
            "/api/v1/workspaces/invitations/accept",
            json!({
                "token": "unknown-token",
                "email": "probe@example.com",
                "display_name": "Probe",
                "password": "short"
            }),
        ))
        .await
        .unwrap();

    assert_eq!(response.status(), StatusCode::NOT_FOUND);
    let mut throttled = None;
    for _ in 0..60 {
        let response = app
            .clone()
            .oneshot(json_request_without_cookie(
                "POST",
                "/api/v1/workspaces/invitations/accept",
                json!({
                    "token": "another-unknown-token",
                    "email": "probe@example.com",
                    "display_name": "Probe",
                    "password": "correct horse battery"
                }),
            ))
            .await
            .unwrap();
        if response.status() == StatusCode::TOO_MANY_REQUESTS {
            throttled = Some(response);
            break;
        }
    }
    assert_eq!(
        response_json(throttled.expect("registration attempts are throttled")).await["code"],
        "invitation_registration_throttled"
    );
    assert_eq!(
        sqlx::query_scalar::<_, i64>(
            "SELECT COUNT(*) FROM audit_events WHERE action = 'invitation.registration_failed'"
        )
        .fetch_one(database.pool())
        .await
        .unwrap(),
        0
    );
    assert_eq!(
        sqlx::query_scalar::<_, i64>(
            "SELECT CAST(SUM(attempt_count) AS BIGINT) FROM security_probe_summaries WHERE kind = 'invitation.registration_invalid'"
        )
        .fetch_one(database.pool())
        .await
        .unwrap(),
        5
    );
}

#[tokio::test]
async fn global_audit_export_follows_every_cursor_page() {
    let database = TestDatabase::new().await.unwrap();
    let identity = Arc::new(IdentityRepository::new((*database).clone()));
    let setup = setup_owner(&identity).await;
    let owner_cookie = format!("__Host-orbit_session={}", setup.1);
    let now = TimestampMillis::now().as_millis();
    for index in 0..125 {
        sqlx::query(
            "INSERT INTO audit_events (id, workspace_id, actor_id, action, outcome, resource_type, \
             request_id, metadata_json, occurred_at) VALUES ($1, NULL, NULL, 'export.test', 'success', \
             'installation', $2, '{}', $3)",
        )
        .bind(Id::new_v7().to_string())
        .bind(format!("export-{index}"))
        .bind(now + index)
        .execute(database.pool())
        .await
        .unwrap();
    }
    let app = workspace_router(WorkspaceState::new(
        identity,
        "https://orbit.test".to_owned(),
        CookieMode::secure(),
    ));

    let response = app
        .oneshot(cookie_request(
            "GET",
            "/api/v1/admin/audit/export?action=export.test&limit=17",
            &owner_cookie,
        ))
        .await
        .unwrap();
    assert_eq!(response.status(), StatusCode::OK);
    let csv = String::from_utf8(
        to_bytes(response.into_body(), usize::MAX)
            .await
            .unwrap()
            .to_vec(),
    )
    .unwrap();
    assert_eq!(csv.lines().skip(1).count(), 125);
}

#[tokio::test]
async fn global_audit_export_returns_before_reading_later_pages() {
    let database = TestDatabase::new().await.unwrap();
    let identity = Arc::new(IdentityRepository::new((*database).clone()));
    let setup = setup_owner(&identity).await;
    let owner_cookie = format!("__Host-orbit_session={}", setup.1);
    let now = TimestampMillis::now().as_millis();
    for index in 0..100 {
        sqlx::query("INSERT INTO audit_events (id, action, outcome, resource_type, request_id, metadata_json, occurred_at) VALUES ($1, 'stream.test', 'success', 'installation', $2, '{}', $3)")
            .bind(Id::new_v7().to_string()).bind(format!("stream-{index}")).bind(now + index).execute(database.pool()).await.unwrap();
    }
    sqlx::query("INSERT INTO audit_events (id, action, outcome, resource_type, request_id, metadata_json, occurred_at) VALUES ('00000000-0000-0000-0000-000000000000', 'stream.test', 'success', 'installation', 'corrupt-tail', '{}', $1)")
        .bind(now - 1).execute(database.pool()).await.unwrap();
    let app = workspace_router(WorkspaceState::new(
        identity,
        "https://orbit.test".to_owned(),
        CookieMode::secure(),
    ));

    let response = app
        .oneshot(cookie_request(
            "GET",
            "/api/v1/admin/audit/export?action=stream.test&limit=100",
            &owner_cookie,
        ))
        .await
        .unwrap();

    assert_eq!(response.status(), StatusCode::OK);
    assert_eq!(
        response.headers()[header::CONTENT_TYPE],
        "text/csv; charset=utf-8"
    );
}

#[tokio::test]
async fn retention_service_installs_a_recurring_schedule_and_runs_it() {
    let database = TestDatabase::new().await.unwrap();
    let repository = WorkspaceRepository::new((*database).clone());
    let shutdown = tokio_util::sync::CancellationToken::new();
    let service_shutdown = shutdown.clone();
    let task = tokio::spawn(async move {
        repository
            .run_retention_service(
                service_shutdown,
                std::time::Duration::from_millis(5),
                orbit_platform::WorkerConfig::new(1)
                    .unwrap()
                    .with_poll_interval(std::time::Duration::from_millis(1)),
            )
            .await
    });
    loop {
        let summaries: i64 = sqlx::query_scalar("SELECT COUNT(*) FROM maintenance_summaries")
            .fetch_one(database.pool())
            .await
            .unwrap();
        if summaries != 0 {
            break;
        }
        tokio::task::yield_now().await;
    }
    assert_eq!(
        sqlx::query_scalar::<_, i64>(
            "SELECT COUNT(*) FROM schedules WHERE job_kind = 'workspace.retention' AND enabled = 1"
        )
        .fetch_one(database.pool())
        .await
        .unwrap(),
        1
    );
    shutdown.cancel();
    task.await.unwrap().unwrap();
}

#[tokio::test]
async fn workspace_api_tokens_are_admin_only_and_revealed_once() {
    let database = TestDatabase::new().await.unwrap();
    let identity = Arc::new(IdentityRepository::new((*database).clone()));
    let setup = setup_owner(&identity).await;
    let owner_cookie = format!("__Host-orbit_session={}", setup.1);
    let project_id: String = sqlx::query_scalar("SELECT id FROM projects WHERE workspace_id = $1 AND deleted_at IS NULL ORDER BY created_at LIMIT 1").bind(&setup.0).fetch_one(database.pool()).await.unwrap();
    let member = create_user(&database, &identity, "token-member@example.com", "Member").await;
    let now = TimestampMillis::now().as_millis();
    sqlx::query("INSERT INTO memberships (id, workspace_id, user_id, role, created_at, updated_at) VALUES ($1, $2, $3, 'member', $4, $5)")
        .bind(Id::new_v7().to_string()).bind(&setup.0).bind(member.0.to_string()).bind(now).bind(now)
        .execute(database.pool()).await.unwrap();
    let app = workspace_router(WorkspaceState::new(
        Arc::clone(&identity),
        "https://orbit.test".to_owned(),
        CookieMode::secure(),
    ))
    .layer(HttpPlatformLayer::new(OriginPolicy::new(
        "https://orbit.test",
    )));
    let path = format!("/api/v1/workspaces/{}/api-tokens", setup.0);

    let forbidden = app
        .clone()
        .oneshot(json_request(
            "POST",
            &path,
            &member.1,
            json!({"name":"Discord", "project_ids": [project_id], "scopes":["tasks:write"]}),
        ))
        .await
        .unwrap();
    assert_eq!(forbidden.status(), StatusCode::FORBIDDEN);

    let invalid_project = app.clone().oneshot(json_request(
        "POST",
        &path,
        &owner_cookie,
        json!({"name":"Invalid project", "project_ids": [Id::new_v7().to_string()], "scopes":["tasks:write"]}),
    )).await.unwrap();
    assert_eq!(invalid_project.status(), StatusCode::NOT_FOUND);

    let invalid_expiration = app.clone().oneshot(json_request(
        "POST",
        &path,
        &owner_cookie,
        json!({"name":"Invalid expiration", "project_ids": [project_id], "scopes":["tasks:write"], "expires_in_days": 14}),
    )).await.unwrap();
    assert_eq!(
        invalid_expiration.status(),
        StatusCode::UNPROCESSABLE_ENTITY
    );
    // Docs act as a person, so a service account cannot have a docs scope.
    for scope in ["docs:read", "docs:write"] {
        let refused = app.clone().oneshot(json_request(
            "POST",
            &path,
            &owner_cookie,
            json!({"name":"Docs bot", "project_ids": [project_id], "scopes":["tasks:read", scope], "service_account": true}),
        )).await.unwrap();
        assert_eq!(
            refused.status(),
            StatusCode::UNPROCESSABLE_ENTITY,
            "{scope}"
        );
    }

    let created = app
        .clone()
        .oneshot(json_request(
            "POST",
            &path,
            &owner_cookie,
            json!({"name":"Discord bot", "project_ids": [project_id], "scopes":["tasks:read", "tasks:write"]}),
        ))
        .await
        .unwrap();
    assert_eq!(created.status(), StatusCode::CREATED);
    assert_eq!(
        created.headers().get(header::CACHE_CONTROL).unwrap(),
        "no-store"
    );
    let created = response_json(created).await;
    let token = created["token"].as_str().unwrap();
    let token_id = created["id"].as_str().unwrap();
    assert!(token.starts_with("orb_"));
    assert_eq!(created["scopes"], json!(["tasks:read", "tasks:write"]));
    assert_eq!(created["project_ids"], json!([project_id]));
    assert_eq!(created["service_account_id"], Value::Null);
    assert_eq!(created["service_account_name"], Value::Null);
    assert_eq!(created["expires_at"], Value::Null);

    let stored: Vec<u8> = sqlx::query_scalar("SELECT token_hash FROM api_tokens WHERE id = $1")
        .bind(token_id)
        .fetch_one(database.pool())
        .await
        .unwrap();
    assert_ne!(stored, token.as_bytes());
    let token_repository = ApiTokenRepository::new((*database).clone());
    let principal = token_repository
        .authenticate(
            token,
            Some(ApiTokenScope::TasksWrite),
            TimestampMillis::now(),
        )
        .await
        .unwrap();
    assert_eq!(principal.workspace_id.to_string(), setup.0);
    assert_eq!(principal.service_account, None);
    assert_eq!(
        principal
            .project_ids
            .iter()
            .map(ToString::to_string)
            .collect::<Vec<_>>(),
        vec![project_id]
    );
    let listed = app
        .clone()
        .oneshot(cookie_request("GET", &path, &owner_cookie))
        .await
        .unwrap();
    assert_eq!(listed.status(), StatusCode::OK);
    let listed = response_json(listed).await;
    assert_eq!(listed[0]["name"], "Discord bot");
    assert!(listed[0].get("token").is_none());

    let revoked = app
        .clone()
        .oneshot(cookie_request(
            "DELETE",
            &format!("{path}/{token_id}"),
            &owner_cookie,
        ))
        .await
        .unwrap();
    assert_eq!(revoked.status(), StatusCode::NO_CONTENT);
    assert!(matches!(
        token_repository
            .authenticate(
                token,
                Some(ApiTokenScope::TasksRead),
                TimestampMillis::now()
            )
            .await,
        Err(ApiTokenError::NotFound)
    ));
    let listed = app
        .oneshot(cookie_request("GET", &path, &owner_cookie))
        .await
        .unwrap();
    assert_eq!(response_json(listed).await, json!([]));
}

#[tokio::test]
async fn retention_service_buries_an_unreadable_job_and_keeps_running() {
    let database = TestDatabase::new().await.unwrap();
    sqlx::query(
        "INSERT INTO jobs (id, kind, payload_json, state, priority, attempt_count, max_attempts, \
         available_at, created_at, updated_at) \
         VALUES ('invalid-job-id', 'workspace.retention', '{}', 'queued', 'normal', 0, 1, $1, $2, $3)",
    )
    .bind(i64::MIN)
    .bind(i64::MIN)
    .bind(i64::MIN)
    .execute(database.pool())
    .await
    .unwrap();

    let shutdown = tokio_util::sync::CancellationToken::new();
    let repository = WorkspaceRepository::new((*database).clone());
    let service = tokio::spawn({
        let shutdown = shutdown.clone();
        async move {
            repository
                .run_retention_service(
                    shutdown,
                    std::time::Duration::from_secs(60),
                    WorkerConfig::new(1)
                        .unwrap()
                        .with_poll_interval(std::time::Duration::from_millis(1)),
                )
                .await
        }
    });

    // A job row the worker cannot read becomes a dead job instead of stopping the server.
    let buried = tokio::time::timeout(std::time::Duration::from_secs(5), async {
        loop {
            let row: Option<(String, Option<String>)> =
                sqlx::query_as("SELECT state, last_error FROM jobs WHERE id = 'invalid-job-id'")
                    .fetch_optional(database.pool())
                    .await
                    .unwrap();
            if let Some((state, last_error)) = row
                && state == "dead"
            {
                break last_error;
            }
            tokio::time::sleep(std::time::Duration::from_millis(5)).await;
        }
    })
    .await
    .expect("the invalid job must be marked dead");
    assert!(
        buried
            .as_deref()
            .is_some_and(|error| error.starts_with("invalid job data")),
        "{buried:?}"
    );
    assert!(
        !service.is_finished(),
        "the retention service keeps running"
    );
    assert!(!shutdown.is_cancelled());

    shutdown.cancel();
    tokio::time::timeout(std::time::Duration::from_secs(5), service)
        .await
        .expect("the retention service stops on shutdown")
        .unwrap()
        .unwrap();
}

#[tokio::test]
async fn admin_user_list_pages_and_searches_by_name_or_email() {
    let database = TestDatabase::new().await.unwrap();
    let identity = Arc::new(IdentityRepository::new((*database).clone()));
    let setup = setup_owner(&identity).await;
    let root_cookie = format!("__Host-orbit_session={}", setup.1);
    create_user(&database, &identity, "ada@example.com", "Ada Lovelace").await;
    create_user(&database, &identity, "bob@example.com", "Bob").await;
    create_user(&database, &identity, "carol@other.test", "Carol").await;
    let app = workspace_router(WorkspaceState::new(
        Arc::clone(&identity),
        "https://orbit.test".to_owned(),
        CookieMode::secure(),
    ));
    let list = |uri: String| {
        let app = app.clone();
        let cookie = root_cookie.clone();
        async move {
            let response = app
                .oneshot(cookie_request("GET", &uri, &cookie))
                .await
                .unwrap();
            assert_eq!(response.status(), StatusCode::OK);
            response_json(response).await
        }
    };

    // Pages of one keep the order: root first, then the oldest accounts.
    let mut emails = Vec::new();
    let mut uri = "/api/v1/admin/users?limit=1".to_owned();
    loop {
        let page = list(uri).await;
        assert_eq!(page["items"].as_array().unwrap().len(), 1);
        emails.push(page["items"][0]["email"].as_str().unwrap().to_owned());
        let Some(cursor) = page["next_cursor"].as_str() else {
            break;
        };
        uri = format!("/api/v1/admin/users?limit=1&cursor={cursor}");
    }
    assert_eq!(
        emails,
        [
            "owner@example.com",
            "ada@example.com",
            "bob@example.com",
            "carol@other.test"
        ]
    );

    let by_name = list("/api/v1/admin/users?q=LOVE".to_owned()).await;
    assert_eq!(by_name["items"].as_array().unwrap().len(), 1);
    assert_eq!(by_name["items"][0]["email"], "ada@example.com");
    let by_email = list("/api/v1/admin/users?q=example.com".to_owned()).await;
    assert_eq!(by_email["items"].as_array().unwrap().len(), 3);
    assert!(by_email["next_cursor"].is_null());
    let wildcard = list("/api/v1/admin/users?q=%25".to_owned()).await;
    assert!(wildcard["items"].as_array().unwrap().is_empty());
}

#[tokio::test]
async fn only_the_owner_changes_or_removes_an_admin_and_admins_still_leave() {
    let database = TestDatabase::new().await.unwrap();
    let identity = Arc::new(IdentityRepository::new((*database).clone()));
    let setup = setup_owner(&identity).await;
    let owner_cookie = format!("__Host-orbit_session={}", setup.1);
    let first = create_user(&database, &identity, "first@example.com", "First").await;
    let second = create_user(&database, &identity, "second@example.com", "Second").await;
    let app = workspace_router(WorkspaceState::new(
        Arc::clone(&identity),
        "https://orbit.test".to_owned(),
        CookieMode::secure(),
    ))
    .layer(HttpPlatformLayer::new(OriginPolicy::new(
        "https://orbit.test",
    )));
    for (email, user) in [
        ("first@example.com", &first),
        ("second@example.com", &second),
    ] {
        invite_and_accept(&app, &setup.0, &owner_cookie, email, "admin", &user.1).await;
    }
    let members = response_json(
        app.clone()
            .oneshot(cookie_request(
                "GET",
                &format!("/api/v1/workspaces/{}/members?limit=100", setup.0),
                &first.1,
            ))
            .await
            .unwrap(),
    )
    .await;
    let row = |user_id: Id| {
        members["items"]
            .as_array()
            .unwrap()
            .iter()
            .find(|item| item["user_id"] == user_id.to_string())
            .unwrap()
            .clone()
    };
    let (first_row, second_row) = (row(first.0), row(second.0));
    // The UI hides the actions an admin may not take on another admin.
    assert_eq!(second_row["can_change_role"], false);
    assert_eq!(second_row["can_remove"], false);
    assert_eq!(first_row["can_remove"], true, "an admin may leave");
    let second_membership = second_row["id"].as_str().unwrap();

    let demote = app
        .clone()
        .oneshot(json_request(
            "PATCH",
            &format!("/api/v1/workspaces/{}/members/{second_membership}", setup.0),
            &first.1,
            json!({"role": "member", "expected_version": 0}),
        ))
        .await
        .unwrap();
    assert_eq!(demote.status(), StatusCode::FORBIDDEN);
    let remove = app
        .clone()
        .oneshot(cookie_request(
            "DELETE",
            &format!(
                "/api/v1/workspaces/{}/members/{second_membership}?expected_version=0",
                setup.0
            ),
            &first.1,
        ))
        .await
        .unwrap();
    assert_eq!(remove.status(), StatusCode::FORBIDDEN);

    let owner_demotes = app
        .clone()
        .oneshot(json_request(
            "PATCH",
            &format!("/api/v1/workspaces/{}/members/{second_membership}", setup.0),
            &owner_cookie,
            json!({"role": "member", "expected_version": 0}),
        ))
        .await
        .unwrap();
    assert_eq!(owner_demotes.status(), StatusCode::NO_CONTENT);
    let leave = app
        .oneshot(cookie_request(
            "DELETE",
            &format!(
                "/api/v1/workspaces/{}/members/{}?expected_version=0",
                setup.0,
                first_row["id"].as_str().unwrap()
            ),
            &first.1,
        ))
        .await
        .unwrap();
    assert_eq!(leave.status(), StatusCode::NO_CONTENT);
}

async fn setup_owner(repository: &IdentityRepository) -> (String, String) {
    let now = TimestampMillis::now();
    repository
        .store_setup_token(
            "operator-secret",
            TimestampMillis::from_millis(now.as_millis() + 60_000),
        )
        .await
        .unwrap();
    let result = repository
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
    (result.workspace_id.to_string(), result.session.token)
}

async fn create_user(
    database: &TestDatabase,
    repository: &IdentityRepository,
    email: &str,
    display_name: &str,
) -> (Id, String) {
    let id = Id::new_v7();
    let now = TimestampMillis::now();
    sqlx::query(
        "INSERT INTO users (id, email, normalized_email, display_name, password_hash, created_at, updated_at) \
         VALUES ($1, $2, $3, $4, 'unused', $5, $6)",
    )
    .bind(id.to_string())
    .bind(email)
    .bind(email.to_ascii_lowercase())
    .bind(display_name)
    .bind(now.as_millis())
    .bind(now.as_millis())
    .execute(database.pool())
    .await
    .unwrap();
    let session = repository
        .create_session(
            &AuthenticatedUser {
                id,
                email: email.to_owned(),
                display_name: display_name.to_owned(),
            },
            now,
        )
        .await
        .unwrap();
    (id, format!("__Host-orbit_session={}", session.token))
}

async fn create_invitation(
    app: &axum::Router,
    workspace_id: &str,
    cookie: &str,
    email: &str,
    role: &str,
) -> Value {
    let response = app
        .clone()
        .oneshot(json_request(
            "POST",
            &format!("/api/v1/workspaces/{workspace_id}/invitations"),
            cookie,
            json!({"email": email, "role": role, "delivery": "manual"}),
        ))
        .await
        .unwrap();
    assert_eq!(response.status(), StatusCode::CREATED);
    response_json(response).await
}

async fn invite_and_accept(
    app: &axum::Router,
    workspace_id: &str,
    inviter_cookie: &str,
    email: &str,
    role: &str,
    recipient_cookie: &str,
) {
    let invitation = create_invitation(app, workspace_id, inviter_cookie, email, role).await;
    let accepted = accept_url(app, recipient_cookie, invitation["url"].as_str().unwrap()).await;
    assert_eq!(accepted.status(), StatusCode::OK);
}

async fn accept_url(app: &axum::Router, cookie: &str, url: &str) -> axum::response::Response {
    let token = url.split("token=").nth(1).unwrap();
    app.clone()
        .oneshot(json_request(
            "POST",
            "/api/v1/workspaces/invitations/accept",
            cookie,
            json!({"token": token}),
        ))
        .await
        .unwrap()
}

fn json_request(method: &str, uri: &str, cookie: &str, value: Value) -> Request<Body> {
    Request::builder()
        .method(method)
        .uri(uri)
        .header(header::CONTENT_TYPE, "application/json")
        .header(header::COOKIE, cookie)
        .header(header::ORIGIN, "https://orbit.test")
        .body(Body::from(value.to_string()))
        .unwrap()
}

fn json_request_without_cookie(method: &str, uri: &str, value: Value) -> Request<Body> {
    Request::builder()
        .method(method)
        .uri(uri)
        .header(header::CONTENT_TYPE, "application/json")
        .header(header::ORIGIN, "https://orbit.test")
        .body(Body::from(value.to_string()))
        .unwrap()
}

fn cookie_request(method: &str, uri: &str, cookie: &str) -> Request<Body> {
    Request::builder()
        .method(method)
        .uri(uri)
        .header(header::COOKIE, cookie)
        .header(header::ORIGIN, "https://orbit.test")
        .body(Body::empty())
        .unwrap()
}

async fn response_json(response: axum::response::Response) -> Value {
    serde_json::from_slice(&to_bytes(response.into_body(), usize::MAX).await.unwrap()).unwrap()
}

/// Makes inserts into `table` that match `when` (an SQL condition on `NEW`) fail with `message`.
async fn fail_inserts(
    database: &orbit_platform::Database,
    name: &str,
    table: &str,
    when: &str,
    message: &str,
) {
    let sql = match database.backend() {
        orbit_platform::Backend::Sqlite => format!(
            "CREATE TRIGGER {name} BEFORE INSERT ON {table} WHEN {when} \
             BEGIN SELECT RAISE(ABORT, '{message}'); END"
        ),
        orbit_platform::Backend::Postgres => format!(
            "CREATE FUNCTION {name}_fn() RETURNS trigger LANGUAGE plpgsql AS $$ \
             BEGIN RAISE EXCEPTION '{message}'; END $$; \
             CREATE TRIGGER {name} BEFORE INSERT ON {table} FOR EACH ROW WHEN ({when}) \
             EXECUTE FUNCTION {name}_fn()"
        ),
    };
    database.execute(&sql).await.unwrap();
}

#[tokio::test]
async fn an_account_owns_at_most_the_instance_limit_of_workspaces() {
    let database = TestDatabase::new().await.unwrap();
    let identity = Arc::new(IdentityRepository::new((*database).clone()));
    // The root user (an instance admin) owns the setup workspace.
    let (root_workspace, root_token) = setup_owner(&identity).await;
    let root_cookie = format!("__Host-orbit_session={root_token}");
    let app = workspace_router(WorkspaceState::new(
        Arc::clone(&identity),
        "https://orbit.test".to_owned(),
        CookieMode::secure(),
    ))
    .layer(HttpPlatformLayer::new(OriginPolicy::new(
        "https://orbit.test",
    )));
    assert_eq!(
        database
            .scalar::<i64>("SELECT max_owned_workspaces FROM instance_settings WHERE id = 1")
            .await
            .unwrap(),
        10
    );
    let save_limits = |cookie: String, limits: Value| {
        let app = app.clone();
        async move {
            app.oneshot(json_request(
                "PUT",
                "/api/v1/admin/settings/limits",
                &cookie,
                limits,
            ))
            .await
            .unwrap()
        }
    };
    let saved = save_limits(
        root_cookie.clone(),
        json!({"max_owned_workspaces": 3, "workspace_storage_quota_bytes": 0}),
    )
    .await;
    assert_eq!(saved.status(), StatusCode::OK);
    // An omitted chat limit stays as it was (20000 by default).
    assert_eq!(
        response_json(saved).await["limits"],
        json!({"max_owned_workspaces": 3, "workspace_storage_quota_bytes": null, "drive_max_file_bytes": 5_000_000_000u64, "image_proxy_fetches": 32, "chat_message_max_chars": 20000})
    );
    for outside in [99, 40_001] {
        let invalid = save_limits(
            root_cookie.clone(),
            json!({"max_owned_workspaces": 3, "chat_message_max_chars": outside}),
        )
        .await;
        assert_eq!(invalid.status(), StatusCode::UNPROCESSABLE_ENTITY);
    }
    let saved = save_limits(
        root_cookie.clone(),
        json!({"max_owned_workspaces": 3, "chat_message_max_chars": 100}),
    )
    .await;
    assert_eq!(
        response_json(saved).await["limits"]["chat_message_max_chars"],
        100
    );
    let (user_id, cookie) = create_user(&database, &identity, "tenant@example.com", "Tenant").await;
    let refused = save_limits(cookie.clone(), json!({"max_owned_workspaces": null})).await;
    assert_eq!(refused.status(), StatusCode::FORBIDDEN);
    let create = |cookie: String, name: String| {
        let app = app.clone();
        async move {
            app.oneshot(json_request(
                "POST",
                "/api/v1/workspaces",
                &cookie,
                json!({ "name": name }),
            ))
            .await
            .unwrap()
        }
    };

    // Concurrent requests cannot pass the limit together: the check runs in the serialized write.
    let responses = futures_util::future::join_all(
        (0..6).map(|index| create(cookie.clone(), format!("Tenant {index}"))),
    )
    .await;
    let mut created = Vec::new();
    for response in responses {
        match response.status() {
            StatusCode::CREATED => created.push(response_json(response).await),
            StatusCode::CONFLICT => {
                let problem = response_json(response).await;
                assert_eq!(problem["code"], "workspace_limit_reached");
                assert!(
                    problem["detail"]
                        .as_str()
                        .unwrap()
                        .contains("at most 3 workspaces")
                );
            }
            status => panic!("unexpected {status}"),
        }
    }
    assert_eq!(created.len(), 3);

    // A workspace in the trash does not count, but restoring it needs a free place again.
    let trashed = created[0]["id"].as_str().unwrap().to_owned();
    let deleted = app
        .clone()
        .oneshot(cookie_request(
            "DELETE",
            &format!("/api/v1/workspaces/{trashed}?expected_version=0"),
            &cookie,
        ))
        .await
        .unwrap();
    assert_eq!(deleted.status(), StatusCode::NO_CONTENT);
    assert_eq!(
        create(cookie.clone(), "Replacement".to_owned())
            .await
            .status(),
        StatusCode::CREATED
    );
    let restored = app
        .clone()
        .oneshot(json_request(
            "POST",
            &format!("/api/v1/workspaces/{trashed}/restore"),
            &cookie,
            json!({ "expected_version": 1 }),
        ))
        .await
        .unwrap();
    assert_eq!(restored.status(), StatusCode::CONFLICT);
    assert_eq!(
        response_json(restored).await["code"],
        "workspace_limit_reached"
    );

    // Ownership cannot be handed to an account at the limit.
    let root_id: Id = sqlx::query_scalar::<_, String>(
        "SELECT user_id FROM memberships WHERE workspace_id = $1 AND role = 'owner'",
    )
    .bind(&root_workspace)
    .fetch_one(database.pool())
    .await
    .unwrap()
    .parse()
    .unwrap();
    let membership_id = Id::new_v7();
    let now = TimestampMillis::now();
    sqlx::query(
        "INSERT INTO memberships (id, workspace_id, user_id, role, version, created_at, updated_at) \
         VALUES ($1, $2, $3, 'admin', 0, $4, $5)",
    )
    .bind(membership_id.to_string())
    .bind(&root_workspace)
    .bind(user_id.to_string())
    .bind(now.as_millis())
    .bind(now.as_millis())
    .execute(database.pool())
    .await
    .unwrap();
    let transfer = WorkspaceRepository::new((*database).clone())
        .transfer_ownership(
            root_workspace.parse().unwrap(),
            membership_id,
            root_id,
            0,
            0,
            "transfer",
            now,
        )
        .await;
    assert!(matches!(
        transfer,
        Err(
            orbit_server::repositories::workspaces::WorkspaceError::OwnedWorkspaceLimit {
                limit: 3
            }
        )
    ));

    // Instance admins are not limited.
    for index in 0..4 {
        assert_eq!(
            create(root_cookie.clone(), format!("Root {index}"))
                .await
                .status(),
            StatusCode::CREATED
        );
    }

    // 0 is unlimited.
    let saved = save_limits(root_cookie.clone(), json!({"max_owned_workspaces": 0})).await;
    assert_eq!(
        response_json(saved).await["limits"]["max_owned_workspaces"],
        Value::Null
    );
    assert_eq!(
        create(cookie.clone(), "Unlimited".to_owned())
            .await
            .status(),
        StatusCode::CREATED
    );
}

#[tokio::test]
async fn limits_roundtrip_drive_max_file_bytes() {
    let database = TestDatabase::new().await.unwrap();
    let identity = Arc::new(IdentityRepository::new((*database).clone()));
    let (_workspace, root_token) = setup_owner(&identity).await;
    let cookie = format!("__Host-orbit_session={root_token}");
    let app = workspace_router(WorkspaceState::new(
        Arc::clone(&identity),
        "https://orbit.test".to_owned(),
        CookieMode::secure(),
    ))
    .layer(HttpPlatformLayer::new(OriginPolicy::new(
        "https://orbit.test",
    )));
    let save = |body: Value| {
        let app = app.clone();
        let cookie = cookie.clone();
        async move {
            app.oneshot(json_request(
                "PUT",
                "/api/v1/admin/settings/limits",
                &cookie,
                body,
            ))
            .await
            .unwrap()
        }
    };
    let stored = || async {
        database
            .scalar::<i64>("SELECT drive_max_file_bytes FROM instance_settings WHERE id = 1")
            .await
            .unwrap()
    };
    assert_eq!(stored().await, 5_000_000_000);

    let saved = save(json!({"drive_max_file_bytes": 2_500_000_000u64})).await;
    assert_eq!(saved.status(), StatusCode::OK);
    assert_eq!(
        response_json(saved).await["limits"]["drive_max_file_bytes"],
        2_500_000_000u64
    );
    assert_eq!(stored().await, 2_500_000_000);

    // A save that leaves the field out keeps it.
    let saved = save(json!({"max_owned_workspaces": 4})).await;
    assert_eq!(saved.status(), StatusCode::OK);
    assert_eq!(stored().await, 2_500_000_000);

    // The bounds are 1 MiB and 5 TB, both allowed.
    for value in [1_048_576u64, 5_000_000_000_000u64] {
        let saved = save(json!({"drive_max_file_bytes": value})).await;
        assert_eq!(saved.status(), StatusCode::OK);
        assert_eq!(stored().await, value as i64);
    }
    for value in [0u64, 1_048_575, 5_000_000_000_001] {
        let refused = save(json!({"drive_max_file_bytes": value})).await;
        assert_eq!(
            refused.status(),
            StatusCode::UNPROCESSABLE_ENTITY,
            "{value}"
        );
        assert_eq!(response_json(refused).await["code"], "invalid_limits");
    }
    assert_eq!(stored().await, 5_000_000_000_000);
}

/// A guest membership and a private channel of the owner and the guest, made in SQL.
async fn guest_in_a_channel(
    database: &TestDatabase,
    identity: &IdentityRepository,
    workspace_id: &str,
) -> (Id, String) {
    let (guest, cookie) = create_user(database, identity, "guest@example.com", "Guest").await;
    let owner: String = sqlx::query_scalar(
        "SELECT user_id FROM memberships WHERE workspace_id = $1 AND role = 'owner'",
    )
    .bind(workspace_id)
    .fetch_one(database.pool())
    .await
    .unwrap();
    let channel = Id::new_v7().to_string();
    let now = TimestampMillis::now().as_millis();
    sqlx::query(
        "INSERT INTO memberships (id, workspace_id, user_id, role, version, created_at, updated_at) \
         VALUES ($1, $2, $3, 'guest', 0, $4, $4)",
    )
    .bind(Id::new_v7().to_string())
    .bind(workspace_id)
    .bind(guest.to_string())
    .bind(now)
    .execute(database.pool())
    .await
    .unwrap();
    sqlx::query(
        "INSERT INTO chat_conversations (id, workspace_id, kind, name, created_by, created_at, updated_at) \
         VALUES ($1, $2, 'private', 'with-guest', $3, $4, $4)",
    )
    .bind(&channel)
    .bind(workspace_id)
    .bind(&owner)
    .bind(now)
    .execute(database.pool())
    .await
    .unwrap();
    for user in [owner, guest.to_string()] {
        sqlx::query(
            "INSERT INTO chat_members (conversation_id, user_id, workspace_id, notify, joined_at) \
             VALUES ($1, $2, $3, 'all', $4)",
        )
        .bind(&channel)
        .bind(user)
        .bind(workspace_id)
        .bind(now)
        .execute(database.pool())
        .await
        .unwrap();
    }
    (guest, cookie)
}

#[tokio::test]
async fn a_guest_sees_only_the_people_of_its_channels() {
    let database = TestDatabase::new().await.unwrap();
    let identity = Arc::new(IdentityRepository::new((*database).clone()));
    let (workspace, owner_token) = setup_owner(&identity).await;
    let owner_cookie = format!("__Host-orbit_session={owner_token}");
    let app = workspace_router(WorkspaceState::new(
        Arc::clone(&identity),
        "https://orbit.test".to_owned(),
        CookieMode::secure(),
    ))
    .layer(HttpPlatformLayer::new(OriginPolicy::new(
        "https://orbit.test",
    )));
    let (stranger, stranger_cookie) =
        create_user(&database, &identity, "stranger@example.com", "Stranger").await;
    invite_and_accept(
        &app,
        &workspace,
        &owner_cookie,
        "stranger@example.com",
        "member",
        &stranger_cookie,
    )
    .await;
    let (guest, guest_cookie) = guest_in_a_channel(&database, &identity, &workspace).await;
    let owner: String = sqlx::query_scalar(
        "SELECT user_id FROM memberships WHERE workspace_id = $1 AND role = 'owner'",
    )
    .bind(&workspace)
    .fetch_one(database.pool())
    .await
    .unwrap();
    let get = |cookie: &str, path: &str| {
        app.clone().oneshot(cookie_request(
            "GET",
            &format!("/api/v1/workspaces/{workspace}{path}"),
            cookie,
        ))
    };

    // The guest: itself and the owner it shares a channel with, without the owner's email.
    let members = response_json(get(&guest_cookie, "/members").await.unwrap()).await;
    let rows: Vec<(&str, &str, &str)> = members["items"]
        .as_array()
        .unwrap()
        .iter()
        .map(|member| {
            (
                member["user_id"].as_str().unwrap(),
                member["role"].as_str().unwrap(),
                member["email"].as_str().unwrap(),
            )
        })
        .collect();
    let guest_text = guest.to_string();
    let mut expected = vec![
        (owner.as_str(), "owner", ""),
        (guest_text.as_str(), "guest", "guest@example.com"),
    ];
    expected.sort_unstable();
    let mut rows = rows;
    rows.sort_unstable();
    assert_eq!(rows, expected);
    // It changes nobody's role and removes nobody, but it may leave.
    for member in members["items"].as_array().unwrap() {
        assert_eq!(member["can_change_role"], false);
        assert_eq!(
            member["can_remove"],
            member["user_id"] == guest_text.as_str()
        );
    }

    // Profiles and notes: only of the people it shares a channel with.
    let profile = |user: &str| format!("/profiles/{user}");
    assert_eq!(
        get(&guest_cookie, &profile(&owner)).await.unwrap().status(),
        StatusCode::OK
    );
    assert_eq!(
        get(&guest_cookie, &profile(&stranger.to_string()))
            .await
            .unwrap()
            .status(),
        StatusCode::NOT_FOUND
    );
    let note = |user: &str| {
        app.clone().oneshot(json_request(
            "PUT",
            &format!("/api/v1/workspaces/{workspace}/profiles/{user}/note"),
            &guest_cookie,
            json!({"body": "Met at the fair"}),
        ))
    };
    assert_eq!(note(&owner).await.unwrap().status(), StatusCode::NO_CONTENT);
    assert_eq!(
        note(&stranger.to_string()).await.unwrap().status(),
        StatusCode::NOT_FOUND
    );

    // A member sees everyone, the guest as a guest, and its profile.
    let members = response_json(get(&stranger_cookie, "/members").await.unwrap()).await;
    let roles: Vec<&str> = members["items"]
        .as_array()
        .unwrap()
        .iter()
        .map(|member| member["role"].as_str().unwrap())
        .collect();
    assert_eq!(roles.len(), 3);
    assert!(roles.contains(&"guest"));
    assert_eq!(
        get(&stranger_cookie, &profile(&guest_text))
            .await
            .unwrap()
            .status(),
        StatusCode::OK
    );

    // The guest leaves.
    let membership: String =
        sqlx::query_scalar("SELECT id FROM memberships WHERE workspace_id = $1 AND user_id = $2")
            .bind(&workspace)
            .bind(&guest_text)
            .fetch_one(database.pool())
            .await
            .unwrap();
    let left = app
        .clone()
        .oneshot(cookie_request(
            "DELETE",
            &format!("/api/v1/workspaces/{workspace}/members/{membership}?expected_version=0"),
            &guest_cookie,
        ))
        .await
        .unwrap();
    assert_eq!(left.status(), StatusCode::NO_CONTENT);
}

/// A channel of `kind` made by the workspace owner, with the owner in it.
async fn owner_channel(
    database: &TestDatabase,
    workspace_id: &str,
    name: &str,
    kind: &str,
) -> String {
    let owner: String = sqlx::query_scalar(
        "SELECT user_id FROM memberships WHERE workspace_id = $1 AND role = 'owner'",
    )
    .bind(workspace_id)
    .fetch_one(database.pool())
    .await
    .unwrap();
    let id = Id::new_v7().to_string();
    let now = TimestampMillis::now().as_millis();
    sqlx::query(
        "INSERT INTO chat_conversations (id, workspace_id, kind, name, created_by, created_at, updated_at) \
         VALUES ($1, $2, $3, $4, $5, $6, $6)",
    )
    .bind(&id)
    .bind(workspace_id)
    .bind(kind)
    .bind(name)
    .bind(&owner)
    .bind(now)
    .execute(database.pool())
    .await
    .unwrap();
    sqlx::query(
        "INSERT INTO chat_members (conversation_id, user_id, workspace_id, notify, joined_at) \
         VALUES ($1, $2, $3, 'all', $4)",
    )
    .bind(&id)
    .bind(&owner)
    .bind(workspace_id)
    .bind(now)
    .execute(database.pool())
    .await
    .unwrap();
    id
}

/// The names of the conversations `user` is in, sorted.
async fn channels_of(database: &TestDatabase, user: &str) -> Vec<String> {
    sqlx::query_scalar(
        "SELECT c.name FROM chat_members m JOIN chat_conversations c ON c.id = m.conversation_id \
         WHERE m.user_id = $1 ORDER BY c.name",
    )
    .bind(user)
    .fetch_all(database.pool())
    .await
    .unwrap()
}

#[tokio::test]
async fn a_guest_invitation_names_private_channels_and_joins_only_them() {
    let database = TestDatabase::new().await.unwrap();
    let identity = Arc::new(IdentityRepository::new((*database).clone()));
    let (workspace, owner_token) = setup_owner(&identity).await;
    let owner_cookie = format!("__Host-orbit_session={owner_token}");
    let app = workspace_router(WorkspaceState::new(
        Arc::clone(&identity),
        "https://orbit.test".to_owned(),
        CookieMode::secure(),
    ))
    .layer(HttpPlatformLayer::new(OriginPolicy::new(
        "https://orbit.test",
    )));
    let launch = owner_channel(&database, &workspace, "launch", "private").await;
    let press = owner_channel(&database, &workspace, "press", "private").await;
    let archived = owner_channel(&database, &workspace, "old", "private").await;
    sqlx::query("UPDATE chat_conversations SET archived_at = 1 WHERE id = $1")
        .bind(&archived)
        .execute(database.pool())
        .await
        .unwrap();
    let news = owner_channel(&database, &workspace, "news", "public").await;
    let invite = |cookie: &str, body: Value| {
        app.clone().oneshot(json_request(
            "POST",
            &format!("/api/v1/workspaces/{workspace}/invitations"),
            cookie,
            body,
        ))
    };
    let guest_body = |channels: Value| {
        json!({"email": "guest@example.com", "role": "guest", "delivery": "manual",
               "conversation_ids": channels})
    };

    // A guest needs open private channels; other roles take none.
    for (body, code) in [
        (guest_body(json!([])), "invalid_guest_channels"),
        (
            json!({"email": "guest@example.com", "role": "guest", "delivery": "manual"}),
            "invalid_guest_channels",
        ),
        (guest_body(json!([news])), "invalid_guest_channels"),
        (guest_body(json!([archived])), "invalid_guest_channels"),
        (
            guest_body(json!([Id::new_v7().to_string()])),
            "invalid_guest_channels",
        ),
        (guest_body(json!(["not-an-id"])), "invalid_guest_channels"),
        (
            json!({"email": "m@example.com", "role": "member", "delivery": "manual",
                   "conversation_ids": [launch]}),
            "invalid_guest_channels",
        ),
    ] {
        let response = invite(&owner_cookie, body.clone()).await.unwrap();
        assert_eq!(
            response.status(),
            StatusCode::UNPROCESSABLE_ENTITY,
            "{body}"
        );
        assert_eq!(response_json(response).await["code"], code);
    }
    // Only members managers invite guests.
    let (member, member_cookie) =
        create_user(&database, &identity, "member@example.com", "Member").await;
    invite_and_accept(
        &app,
        &workspace,
        &owner_cookie,
        "member@example.com",
        "member",
        &member_cookie,
    )
    .await;
    let response = invite(&member_cookie, guest_body(json!([launch])))
        .await
        .unwrap();
    assert_eq!(response.status(), StatusCode::FORBIDDEN);
    // An owner who is not in a private channel cannot bring a guest into it.
    let secret = owner_channel(&database, &workspace, "secret", "private").await;
    sqlx::query("DELETE FROM chat_members WHERE conversation_id = $1")
        .bind(&secret)
        .execute(database.pool())
        .await
        .unwrap();
    let response = invite(&owner_cookie, guest_body(json!([secret])))
        .await
        .unwrap();
    assert_eq!(response.status(), StatusCode::FORBIDDEN);

    // A second invitation replaces the first one and its channels.
    let first = invite(&owner_cookie, guest_body(json!([press])))
        .await
        .unwrap();
    assert_eq!(first.status(), StatusCode::CREATED);
    let response = invite(&owner_cookie, guest_body(json!([launch, press, launch])))
        .await
        .unwrap();
    assert_eq!(response.status(), StatusCode::CREATED);
    let invitation = response_json(response).await;
    assert_eq!(invitation["invitation"]["role"], "guest");
    let url = invitation["url"].as_str().unwrap();
    let token = url.split("token=").nth(1).unwrap();
    let preview = response_json(
        app.clone()
            .oneshot(json_request_without_cookie(
                "POST",
                "/api/v1/workspaces/invitations/preview",
                json!({"token": token}),
            ))
            .await
            .unwrap(),
    )
    .await;
    assert_eq!(preview["channels"], json!(["launch", "press"]));

    // The guest joins its channels and no public one, not #general.
    sqlx::query("UPDATE chat_conversations SET kind = 'public' WHERE id = $1")
        .bind(&press)
        .execute(database.pool())
        .await
        .unwrap();
    let (guest, guest_cookie) =
        create_user(&database, &identity, "guest@example.com", "Guest").await;
    // With no channel left to join, the guest cannot accept; the invitation stays pending.
    let set_archived = |at: Option<i64>| {
        sqlx::query("UPDATE chat_conversations SET archived_at = $1 WHERE id = $2")
            .bind(at)
            .bind(&launch)
            .execute(database.pool())
    };
    set_archived(Some(1)).await.unwrap();
    assert_eq!(
        accept_url(&app, &guest_cookie, url).await.status(),
        StatusCode::CONFLICT
    );
    set_archived(None).await.unwrap();
    assert_eq!(
        accept_url(&app, &guest_cookie, url).await.status(),
        StatusCode::OK
    );
    let guest = guest.to_string();
    assert_eq!(channels_of(&database, &guest).await, ["launch"]);
    let joined: i64 = sqlx::query_scalar(
        "SELECT COUNT(*) FROM chat_messages WHERE conversation_id = $1 AND kind = 'join' AND author_id = $2",
    )
    .bind(&launch)
    .bind(&guest)
    .fetch_one(database.pool())
    .await
    .unwrap();
    assert_eq!(joined, 1);
    let workspace_record = response_json(
        app.clone()
            .oneshot(cookie_request(
                "GET",
                &format!("/api/v1/workspaces/{workspace}"),
                &guest_cookie,
            ))
            .await
            .unwrap(),
    )
    .await;
    assert_eq!(workspace_record["role"], "guest");

    // A member never becomes a guest; a guest becomes a member and joins the public channels.
    let membership = |user: String| {
        let database = &database;
        let workspace = &workspace;
        async move {
            sqlx::query_as::<_, (String, i64)>(
                "SELECT id, version FROM memberships WHERE workspace_id = $1 AND user_id = $2",
            )
            .bind(workspace)
            .bind(user)
            .fetch_one(database.pool())
            .await
            .unwrap()
        }
    };
    let change = |id: String, role: &str, version: i64| {
        app.clone().oneshot(json_request(
            "PATCH",
            &format!("/api/v1/workspaces/{workspace}/members/{id}"),
            &owner_cookie,
            json!({"role": role, "expected_version": version}),
        ))
    };
    let (id, version) = membership(member.to_string()).await;
    assert_eq!(
        change(id, "guest", version).await.unwrap().status(),
        StatusCode::FORBIDDEN
    );
    let (id, version) = membership(guest.clone()).await;
    assert_eq!(
        change(id, "member", version).await.unwrap().status(),
        StatusCode::NO_CONTENT
    );
    assert_eq!(
        channels_of(&database, &guest).await,
        ["general", "launch", "news", "press"]
    );
}

#[tokio::test]
async fn a_guest_who_registers_from_its_invitation_joins_its_channels() {
    let database = TestDatabase::new().await.unwrap();
    let identity = Arc::new(IdentityRepository::new((*database).clone()));
    let (workspace, owner_token) = setup_owner(&identity).await;
    let owner_cookie = format!("__Host-orbit_session={owner_token}");
    let app = workspace_router(WorkspaceState::new(
        Arc::clone(&identity),
        "https://orbit.test".to_owned(),
        CookieMode::secure(),
    ));
    let launch = owner_channel(&database, &workspace, "launch", "private").await;
    let response = app
        .clone()
        .oneshot(json_request(
            "POST",
            &format!("/api/v1/workspaces/{workspace}/invitations"),
            &owner_cookie,
            json!({"email": "new@example.com", "role": "guest", "delivery": "manual",
                   "conversation_ids": [launch]}),
        ))
        .await
        .unwrap();
    assert_eq!(response.status(), StatusCode::CREATED);
    let invitation = response_json(response).await;
    let token = invitation["url"]
        .as_str()
        .unwrap()
        .split("token=")
        .nth(1)
        .unwrap()
        .to_owned();
    let register = || {
        app.clone().oneshot(json_request_without_cookie(
            "POST",
            "/api/v1/workspaces/invitations/accept",
            json!({"token": token, "email": "new@example.com", "display_name": "New Guest",
                   "password": "long enough passphrase"}),
        ))
    };
    // With no channel left to join, the guest cannot register; nothing is created.
    let set_kind = |kind: &'static str| {
        sqlx::query("UPDATE chat_conversations SET kind = $1 WHERE id = $2")
            .bind(kind)
            .bind(&launch)
            .execute(database.pool())
    };
    set_kind("public").await.unwrap();
    assert_eq!(register().await.unwrap().status(), StatusCode::CONFLICT);
    let users: i64 =
        sqlx::query_scalar("SELECT COUNT(*) FROM users WHERE normalized_email = 'new@example.com'")
            .fetch_one(database.pool())
            .await
            .unwrap();
    assert_eq!(users, 0);
    set_kind("private").await.unwrap();
    assert_eq!(register().await.unwrap().status(), StatusCode::CREATED);
    let user: String =
        sqlx::query_scalar("SELECT id FROM users WHERE normalized_email = 'new@example.com'")
            .fetch_one(database.pool())
            .await
            .unwrap();
    let role: String =
        sqlx::query_scalar("SELECT role FROM memberships WHERE workspace_id = $1 AND user_id = $2")
            .bind(&workspace)
            .bind(&user)
            .fetch_one(database.pool())
            .await
            .unwrap();
    assert_eq!(role, "guest");
    assert_eq!(channels_of(&database, &user).await, ["launch"]);
}

#[tokio::test]
async fn removing_a_member_revokes_their_own_api_tokens_for_good() {
    let database = TestDatabase::new().await.unwrap();
    let identity = Arc::new(IdentityRepository::new((*database).clone()));
    let setup = setup_owner(&identity).await;
    let owner_cookie = format!("__Host-orbit_session={}", setup.1);
    let project_id: String = sqlx::query_scalar("SELECT id FROM projects WHERE workspace_id = $1 AND deleted_at IS NULL ORDER BY created_at LIMIT 1").bind(&setup.0).fetch_one(database.pool()).await.unwrap();
    let admin = create_user(&database, &identity, "token-admin@example.com", "Admin").await;
    let membership_id = Id::new_v7().to_string();
    let insert_membership = |id: String| {
        let now = TimestampMillis::now().as_millis();
        sqlx::query("INSERT INTO memberships (id, workspace_id, user_id, role, created_at, updated_at) VALUES ($1, $2, $3, 'admin', $4, $5)")
            .bind(id).bind(setup.0.clone()).bind(admin.0.to_string()).bind(now).bind(now)
            .execute(database.pool())
    };
    insert_membership(membership_id.clone()).await.unwrap();
    let app = workspace_router(WorkspaceState::new(
        Arc::clone(&identity),
        "https://orbit.test".to_owned(),
        CookieMode::secure(),
    ))
    .layer(HttpPlatformLayer::new(OriginPolicy::new(
        "https://orbit.test",
    )));
    let created = app
        .clone()
        .oneshot(json_request(
            "POST",
            &format!("/api/v1/workspaces/{}/api-tokens", setup.0),
            &admin.1,
            json!({"name":"Script", "project_ids": [project_id], "scopes":["tasks:read"]}),
        ))
        .await
        .unwrap();
    assert_eq!(created.status(), StatusCode::CREATED);
    let token = response_json(created).await["token"]
        .as_str()
        .unwrap()
        .to_owned();

    let removed = app
        .oneshot(cookie_request(
            "DELETE",
            &format!(
                "/api/v1/workspaces/{}/members/{membership_id}?expected_version=0",
                setup.0
            ),
            &owner_cookie,
        ))
        .await
        .unwrap();
    assert_eq!(removed.status(), StatusCode::NO_CONTENT);
    // The person rejoins: the old token must stay dead.
    insert_membership(Id::new_v7().to_string()).await.unwrap();
    let tokens = ApiTokenRepository::new((*database).clone());
    assert!(
        tokens
            .authenticate(
                &token,
                Some(ApiTokenScope::TasksRead),
                TimestampMillis::now()
            )
            .await
            .is_err()
    );
}

#[tokio::test]
async fn a_token_without_a_task_scope_needs_no_project_and_gets_no_task_access() {
    let database = TestDatabase::new().await.unwrap();
    let identity = Arc::new(IdentityRepository::new((*database).clone()));
    let (workspace_id, session) = setup_owner(&identity).await;
    let owner_cookie = format!("__Host-orbit_session={session}");
    let project_id: String = sqlx::query_scalar("SELECT id FROM projects WHERE workspace_id = $1 AND deleted_at IS NULL ORDER BY created_at LIMIT 1").bind(&workspace_id).fetch_one(database.pool()).await.unwrap();
    let app = workspace_router(WorkspaceState::new(
        Arc::clone(&identity),
        "https://orbit.test".to_owned(),
        CookieMode::secure(),
    ))
    .layer(HttpPlatformLayer::new(OriginPolicy::new(
        "https://orbit.test",
    )));
    let path = format!("/api/v1/workspaces/{workspace_id}/api-tokens");

    // A task scope still needs a project.
    let no_project = app
        .clone()
        .oneshot(json_request(
            "POST",
            &path,
            &owner_cookie,
            json!({"name":"Tasks", "project_ids": [], "scopes":["tasks:read", "docs:read"]}),
        ))
        .await
        .unwrap();
    assert_eq!(no_project.status(), StatusCode::UNPROCESSABLE_ENTITY);

    let token_repository = ApiTokenRepository::new((*database).clone());
    // Projects sent without a task scope have no effect, so none are stored.
    for (name, project_ids) in [
        ("Docs", json!([])),
        ("Docs with project", json!([project_id])),
    ] {
        let created = app
            .clone()
            .oneshot(json_request(
                "POST",
                &path,
                &owner_cookie,
                json!({"name": name, "project_ids": project_ids, "scopes":["docs:read", "chat:read"]}),
            ))
            .await
            .unwrap();
        assert_eq!(created.status(), StatusCode::CREATED, "{name}");
        let created = response_json(created).await;
        assert_eq!(created["project_ids"], json!([]), "{name}");
        let token = created["token"].as_str().unwrap();

        let principal = token_repository
            .authenticate(token, Some(ApiTokenScope::DocsRead), TimestampMillis::now())
            .await
            .unwrap();
        assert!(principal.project_ids.is_empty(), "{name}");
        assert!(
            token_repository
                .authenticate(
                    token,
                    Some(ApiTokenScope::TasksRead),
                    TimestampMillis::now()
                )
                .await
                .is_err(),
            "{name}"
        );
    }
}

#[tokio::test]
async fn the_image_proxy_limit_is_saved_in_admin_unless_the_environment_sets_it() {
    let database = TestDatabase::new().await.unwrap();
    let identity = Arc::new(IdentityRepository::new((*database).clone()));
    let (_, root_token) = setup_owner(&identity).await;
    let cookie = format!("__Host-orbit_session={root_token}");
    let app = workspace_router(WorkspaceState::new(
        Arc::clone(&identity),
        "https://orbit.test".to_owned(),
        CookieMode::secure(),
    ))
    .layer(HttpPlatformLayer::new(OriginPolicy::new(
        "https://orbit.test",
    )));
    let save = |limits: Value| {
        let (app, cookie) = (app.clone(), cookie.clone());
        async move {
            let response = app
                .oneshot(json_request(
                    "PUT",
                    "/api/v1/admin/settings/limits",
                    &cookie,
                    limits,
                ))
                .await
                .unwrap();
            let status = response.status();
            (status, response_json(response).await)
        }
    };

    let (status, view) = save(json!({"max_owned_workspaces": null, "workspace_storage_quota_bytes": null, "image_proxy_fetches": 8})).await;
    assert_eq!(status, StatusCode::OK);
    assert_eq!(view["limits"]["image_proxy_fetches"], 8);
    assert_eq!(view["environment"]["image_proxy_fetches"], false);
    // Left out, it stays.
    let (_, view) =
        save(json!({"max_owned_workspaces": 2, "workspace_storage_quota_bytes": null})).await;
    assert_eq!(view["limits"]["image_proxy_fetches"], 8);
    for fetches in [0, 257] {
        let (status, view) = save(json!({"max_owned_workspaces": null, "workspace_storage_quota_bytes": null, "image_proxy_fetches": fetches})).await;
        assert_eq!(status, StatusCode::UNPROCESSABLE_ENTITY, "{fetches}");
        assert_eq!(view["code"], "invalid_image_proxy_fetches");
    }

    // `ORBIT_IMAGE_PROXY_FETCHES` replaces the saved value, and Admin cannot change it.
    orbit_server::repositories::environment_settings::EnvironmentSettings::from_config(
        &orbit_platform::InstanceConfig {
            image_proxy_fetches: Some(12),
            ..orbit_platform::InstanceConfig::default()
        },
        &[7; 32],
    )
    .unwrap()
    .install(&database);
    let (status, view) = save(json!({"max_owned_workspaces": null, "workspace_storage_quota_bytes": null, "image_proxy_fetches": 12})).await;
    assert_eq!(status, StatusCode::OK);
    assert_eq!(view["limits"]["image_proxy_fetches"], 12);
    assert_eq!(view["environment"]["image_proxy_fetches"], true);
    let (status, view) = save(json!({"max_owned_workspaces": null, "workspace_storage_quota_bytes": null, "image_proxy_fetches": 20})).await;
    assert_eq!(status, StatusCode::CONFLICT);
    assert_eq!(view["code"], "set_by_environment");
    // The saved value is kept for when the variable goes.
    assert_eq!(
        database
            .scalar::<i64>("SELECT image_proxy_fetches FROM instance_settings WHERE id = 1")
            .await
            .unwrap(),
        8
    );
}
