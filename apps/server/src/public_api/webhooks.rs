//! Outgoing webhooks for personal tokens with `webhooks:manage`. The handlers and checks are the
//! web app's (`crate::webhooks::routes`), so their errors keep its problem codes
//! (`422 validation_failed` with the field in `detail`, `403 webhook_manager_required`, …).
use axum::extract::Path;
use axum::response::Response;
use axum::routing::{get, post};
use axum::{Json, Router};

use super::PublicApiState;
use crate::task_routes::{ApiError, ApiJson};
use crate::webhooks::routes::{
    self as core, Call, CreateBody, Created, SigningSecret, UpdateBody, WebhookState,
};
use crate::webhooks::store::{Delivery, Subscription};

pub(super) fn routes(state: Option<WebhookState>) -> Router<PublicApiState> {
    let Some(state) = state else {
        return Router::new();
    };
    Router::new()
        .route("/webhooks", get(list_webhooks).post(create_webhook))
        .route(
            "/webhooks/{webhook_id}",
            get(get_webhook)
                .patch(update_webhook)
                .delete(delete_webhook),
        )
        .route(
            "/webhooks/{webhook_id}/rotate-secret",
            post(rotate_webhook_secret),
        )
        .route(
            "/webhooks/{webhook_id}/deliveries",
            get(list_webhook_deliveries),
        )
        .route(
            "/webhooks/{webhook_id}/deliveries/{delivery_id}/retry",
            post(retry_webhook_delivery),
        )
        .with_state(state)
}

const SCOPE: &str = "Scope: `webhooks:manage` (personal tokens only); the token's creator must be a workspace owner or admin when the call runs (`403 webhook_manager_required`).";

#[utoipa::path(
    get,
    path = "/api/public/v1/workspaces/{workspace_id}/webhooks",
    operation_id = "public_list_webhooks",
    tag = "public-api",
    summary = "The workspace's webhook subscriptions, oldest first",
    description = SCOPE,
    params(("workspace_id" = String, Path, description = "The token's workspace, from `GET /me`.")),
    responses((status = 200, description = "The subscriptions", body = Vec<Subscription>)),
    security(("bearerAuth" = []))
)]
pub(crate) async fn list_webhooks(call: Call) -> Result<Json<Vec<Subscription>>, ApiError> {
    core::list_webhooks(call).await
}

#[utoipa::path(
    post,
    path = "/api/public/v1/workspaces/{workspace_id}/webhooks",
    operation_id = "public_create_webhook",
    tag = "public-api",
    summary = "Subscribe a URL to task events of some projects",
    description = "The answer holds the signing secret, once. The URL must be a public https URL. Scope: `webhooks:manage`.",
    params(("workspace_id" = String, Path, description = "The token's workspace, from `GET /me`.")),
    request_body = CreateBody,
    responses((status = 201, description = "The subscription and its signing secret", body = Created)),
    security(("bearerAuth" = []))
)]
pub(crate) async fn create_webhook(
    call: Call,
    body: ApiJson<CreateBody>,
) -> Result<Response, ApiError> {
    core::create_webhook(call, body).await
}

#[utoipa::path(
    get,
    path = "/api/public/v1/workspaces/{workspace_id}/webhooks/{webhook_id}",
    operation_id = "public_get_webhook",
    tag = "public-api",
    summary = "One webhook subscription",
    description = SCOPE,
    params(("workspace_id" = String, Path, description = "The token's workspace, from `GET /me`."), ("webhook_id" = String, Path)),
    responses((status = 200, description = "The subscription", body = Subscription)),
    security(("bearerAuth" = []))
)]
pub(crate) async fn get_webhook(
    call: Call,
    path: Path<(String, String)>,
) -> Result<Json<Subscription>, ApiError> {
    core::get_webhook(call, path).await
}

#[utoipa::path(
    patch,
    path = "/api/public/v1/workspaces/{workspace_id}/webhooks/{webhook_id}",
    operation_id = "public_update_webhook",
    tag = "public-api",
    summary = "Change a webhook subscription",
    description = "A missing field keeps its value. Turning it off cancels its pending deliveries. Scope: `webhooks:manage`.",
    params(("workspace_id" = String, Path, description = "The token's workspace, from `GET /me`."), ("webhook_id" = String, Path)),
    request_body = UpdateBody,
    responses((status = 200, description = "The subscription", body = Subscription)),
    security(("bearerAuth" = []))
)]
pub(crate) async fn update_webhook(
    call: Call,
    path: Path<(String, String)>,
    body: ApiJson<UpdateBody>,
) -> Result<Json<Subscription>, ApiError> {
    core::update_webhook(call, path, body).await
}

#[utoipa::path(
    delete,
    path = "/api/public/v1/workspaces/{workspace_id}/webhooks/{webhook_id}",
    operation_id = "public_delete_webhook",
    tag = "public-api",
    summary = "Delete a webhook subscription with its deliveries",
    description = "Pending deliveries are not sent. Scope: `webhooks:manage`.",
    params(("workspace_id" = String, Path, description = "The token's workspace, from `GET /me`."), ("webhook_id" = String, Path)),
    responses((status = 204, description = "The subscription is deleted")),
    security(("bearerAuth" = []))
)]
pub(crate) async fn delete_webhook(
    call: Call,
    path: Path<(String, String)>,
) -> Result<axum::http::StatusCode, ApiError> {
    core::delete_webhook(call, path).await
}

#[utoipa::path(
    post,
    path = "/api/public/v1/workspaces/{workspace_id}/webhooks/{webhook_id}/rotate-secret",
    operation_id = "public_rotate_webhook_secret",
    tag = "public-api",
    summary = "Replace a webhook's signing secret",
    description = "Deliveries sent from now on, retries included, use the new secret. Scope: `webhooks:manage`.",
    params(("workspace_id" = String, Path, description = "The token's workspace, from `GET /me`."), ("webhook_id" = String, Path)),
    responses((status = 200, description = "The new signing secret, shown once", body = SigningSecret)),
    security(("bearerAuth" = []))
)]
pub(crate) async fn rotate_webhook_secret(
    call: Call,
    path: Path<(String, String)>,
) -> Result<Json<SigningSecret>, ApiError> {
    core::rotate_webhook_secret(call, path).await
}

#[utoipa::path(
    get,
    path = "/api/public/v1/workspaces/{workspace_id}/webhooks/{webhook_id}/deliveries",
    operation_id = "public_list_webhook_deliveries",
    tag = "public-api",
    summary = "A webhook's newest 50 deliveries",
    description = "Finished deliveries are kept for 30 days. Scope: `webhooks:manage`.",
    params(("workspace_id" = String, Path, description = "The token's workspace, from `GET /me`."), ("webhook_id" = String, Path)),
    responses((status = 200, description = "The deliveries, newest first", body = Vec<Delivery>)),
    security(("bearerAuth" = []))
)]
pub(crate) async fn list_webhook_deliveries(
    call: Call,
    path: Path<(String, String)>,
) -> Result<Json<Vec<Delivery>>, ApiError> {
    core::list_webhook_deliveries(call, path).await
}

#[utoipa::path(
    post,
    path = "/api/public/v1/workspaces/{workspace_id}/webhooks/{webhook_id}/deliveries/{delivery_id}/retry",
    operation_id = "public_retry_webhook_delivery",
    tag = "public-api",
    summary = "Send a failed or cancelled delivery again",
    description = "Same body and `webhook-id`, with a fresh set of retries; `409 webhook_delivery_not_retryable` for a pending or delivered one. Scope: `webhooks:manage`.",
    params(("workspace_id" = String, Path, description = "The token's workspace, from `GET /me`."), ("webhook_id" = String, Path), ("delivery_id" = String, Path)),
    responses((status = 200, description = "The delivery, queued again", body = Delivery)),
    security(("bearerAuth" = []))
)]
pub(crate) async fn retry_webhook_delivery(
    call: Call,
    path: Path<(String, String, String)>,
) -> Result<Json<Delivery>, ApiError> {
    core::retry_webhook_delivery(call, path).await
}
