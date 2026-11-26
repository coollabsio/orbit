//! Documentation-only stubs for the Drive routes: `#[utoipa::path]` needs a function to hang on, and the real
//! handlers are shared between the session routes and the public API, which tell the two apart by path. The
//! stubs sit here, with the request and response types of the handlers in scope, and `openapi.rs` lists them.

#![allow(dead_code)]

use serde::Serialize;
use utoipa::ToSchema;

use super::{
    CopyBody, CreateDriveBody, CreateFolderBody, DriveList, DriveMemberList, ItemList, MoveBody,
    RenameBody, SaveBody, SetMemberBody, SetShareBody, TrashBody, UpdateDriveBody,
};
use crate::drive::admin::{AdminDriveList, OrphanList, TransferBody};
use crate::drive::items::{HitPage, ItemPage, ItemView};
use crate::drive::model::{DriveItemRecord, DriveMemberRecord, DriveRecord, DriveShareRecord};
use crate::drive::shares::AccessList;

/// The problem body of the Drive routes (`application/problem+json`). `code` is one of:
/// `drive_not_found`, `drive_forbidden`, `validation_failed`, `conflict` (a stale `expected_version`),
/// `name_taken`, `last_manager`, `project_has_drive`, `item_not_ready`, `upload_busy`, `upload_complete`,
/// `upload_offset_mismatch`, `copy_too_large`, `item_is_folder`, `item_not_folder`, `item_trashed`,
/// `move_into_descendant`, `not_trashed`, `parent_unavailable`, `share_guest`, `share_with_self`, `too_deep`,
/// `too_many_items`, `drive_file_too_large`, `storage_quota_exceeded`, `upload_length_exceeded`,
/// `upload_locked`, `unsupported_media_type`, `invalid_header`, `invalid_upload_metadata`, `part_too_small`,
/// `too_many_parts`, `upload_body_incomplete`, `upload_defer_length_unsupported`, `upload_length_required`,
/// `upload_offset_required`, `zip_busy`, `zip_too_large`, `workspace_read_only`, `insufficient_scope`,
/// `service_unavailable` and `internal_error`.
#[derive(Serialize, ToSchema)]
#[schema(as = DriveProblem)]
pub(crate) struct DriveProblem {
    #[serde(rename = "type")]
    type_uri: String,
    title: String,
    status: u16,
    code: String,
    detail: String,
    instance: String,
    request_id: String,
}

/// The bytes of a file.
#[derive(ToSchema)]
#[schema(value_type = String, format = Binary)]
pub(crate) struct DriveFileBytes(Vec<u8>);

/// A ZIP archive.
#[derive(ToSchema)]
#[schema(value_type = String, format = Binary)]
pub(crate) struct DriveZipBytes(Vec<u8>);

/// The next bytes of an upload.
#[derive(ToSchema)]
#[schema(value_type = String, format = Binary)]
pub(crate) struct DriveUploadBytes(Vec<u8>);

#[utoipa::path(
    get,
    path = "/api/v1/workspaces/{workspace_id}/drive/drives",
    operation_id = "list_drives",
    summary = "The drives the caller can open",
    params(("workspace_id" = String, Path)),
    responses((status = 200, description = "The drives the caller can open", body = DriveList))
)]
pub(crate) fn list_drives() {}

#[utoipa::path(
    get,
    path = "/api/v1/workspaces/{workspace_id}/drive/drives/personal",
    operation_id = "get_personal_drive",
    summary = "The caller's My Drive (created on first use)",
    params(("workspace_id" = String, Path)),
    responses((status = 200, description = "The caller's My Drive (created on first use)", body = DriveRecord))
)]
pub(crate) fn get_personal_drive() {}

#[utoipa::path(
    post,
    path = "/api/v1/workspaces/{workspace_id}/drive/drives",
    operation_id = "create_drive",
    summary = "Create a shared drive",
    params(("workspace_id" = String, Path)),
    request_body = CreateDriveBody,
    responses((status = 201, description = "Create a shared drive", body = DriveRecord))
)]
pub(crate) fn create_drive() {}

#[utoipa::path(
    patch,
    path = "/api/v1/workspaces/{workspace_id}/drive/drives/{drive_id}",
    operation_id = "update_drive",
    summary = "Rename, re-icon or link a shared drive",
    params(("workspace_id" = String, Path), ("drive_id" = String, Path)),
    request_body = UpdateDriveBody,
    responses((status = 200, description = "Rename, re-icon or link a shared drive", body = DriveRecord))
)]
pub(crate) fn update_drive() {}

#[utoipa::path(
    patch,
    path = "/api/v1/workspaces/{workspace_id}/drive/admin/drives/{drive_id}",
    operation_id = "admin_update_drive",
    summary = "Update any shared drive as a workspace owner or admin",
    params(("workspace_id" = String, Path), ("drive_id" = String, Path)),
    request_body = UpdateDriveBody,
    responses((status = 200, description = "Update any shared drive as a workspace owner or admin", body = DriveRecord))
)]
pub(crate) fn admin_update_drive() {}

#[utoipa::path(
    delete,
    path = "/api/v1/workspaces/{workspace_id}/drive/drives/{drive_id}",
    operation_id = "trash_drive",
    summary = "Delete a shared drive",
    description = "The drive disappears at once and frees its linked project. It and all its files are deleted for good after 30 days; there is no restore.",
    params(("workspace_id" = String, Path), ("drive_id" = String, Path), ("expected_version" = u64, Query, description = "The drive's current version")),
    responses((status = 204, description = "The drive is deleted"))
)]
pub(crate) fn trash_drive() {}

#[utoipa::path(
    get,
    path = "/api/v1/workspaces/{workspace_id}/drive/drives/{drive_id}/members",
    operation_id = "list_drive_members",
    summary = "The members of a shared drive",
    params(("workspace_id" = String, Path), ("drive_id" = String, Path)),
    responses((status = 200, description = "The members of a shared drive", body = DriveMemberList))
)]
pub(crate) fn list_drive_members() {}

#[utoipa::path(
    put,
    path = "/api/v1/workspaces/{workspace_id}/drive/drives/{drive_id}/members/{user_id}",
    operation_id = "set_drive_member",
    summary = "Add a member or change a member's role",
    params(("workspace_id" = String, Path), ("drive_id" = String, Path), ("user_id" = String, Path)),
    request_body = SetMemberBody,
    responses((status = 200, description = "Add a member or change a member's role", body = DriveMemberRecord))
)]
pub(crate) fn set_drive_member() {}

#[utoipa::path(
    put,
    path = "/api/v1/workspaces/{workspace_id}/drive/admin/drives/{drive_id}/members/{user_id}",
    operation_id = "admin_set_drive_member",
    summary = "Add a member or change a role as a workspace owner or admin",
    params(("workspace_id" = String, Path), ("drive_id" = String, Path), ("user_id" = String, Path)),
    request_body = SetMemberBody,
    responses((status = 200, description = "Add a member or change a role as a workspace owner or admin", body = DriveMemberRecord))
)]
pub(crate) fn admin_set_drive_member() {}

#[utoipa::path(
    delete,
    path = "/api/v1/workspaces/{workspace_id}/drive/drives/{drive_id}/members/{user_id}",
    operation_id = "remove_drive_member",
    summary = "Remove a member from a shared drive",
    params(("workspace_id" = String, Path), ("drive_id" = String, Path), ("user_id" = String, Path)),
    responses((status = 204, description = "Remove a member from a shared drive"))
)]
pub(crate) fn remove_drive_member() {}

#[utoipa::path(
    delete,
    path = "/api/v1/workspaces/{workspace_id}/drive/admin/drives/{drive_id}/members/{user_id}",
    operation_id = "admin_remove_drive_member",
    summary = "Remove a member as a workspace owner or admin",
    params(("workspace_id" = String, Path), ("drive_id" = String, Path), ("user_id" = String, Path)),
    responses((status = 204, description = "Remove a member as a workspace owner or admin"))
)]
pub(crate) fn admin_remove_drive_member() {}

#[utoipa::path(
    get,
    path = "/api/v1/workspaces/{workspace_id}/drive/drives/{drive_id}/items",
    operation_id = "list_drive_items",
    summary = "One page of a folder",
    params(("workspace_id" = String, Path), ("drive_id" = String, Path), ("parent_id" = Option<String>, Query, description = "The folder to list; absent: the drive root"), ("cursor" = Option<String>, Query, description = "The `next_cursor` of the previous page"), ("sort" = Option<String>, Query, description = "`name` (default), `modified` or `size`. Folders come first"), ("desc" = Option<bool>, Query, description = "Sort descending"), ("limit" = Option<usize>, Query, description = "1 to 200")),
    responses((status = 200, description = "One page of a folder", body = ItemPage))
)]
pub(crate) fn list_drive_items() {}

#[utoipa::path(
    get,
    path = "/api/v1/workspaces/{workspace_id}/drive/items/{item_id}",
    operation_id = "get_drive_item",
    summary = "An item with its path and the caller's role",
    params(("workspace_id" = String, Path), ("item_id" = String, Path)),
    responses((status = 200, description = "An item with its path and the caller's role", body = ItemView))
)]
pub(crate) fn get_drive_item() {}

#[utoipa::path(
    post,
    path = "/api/v1/workspaces/{workspace_id}/drive/folders",
    operation_id = "create_drive_folder",
    summary = "Create a folder",
    params(("workspace_id" = String, Path)),
    request_body = CreateFolderBody,
    responses((status = 201, description = "Create a folder", body = DriveItemRecord))
)]
pub(crate) fn create_drive_folder() {}

#[utoipa::path(
    post,
    path = "/api/v1/workspaces/{workspace_id}/drive/save",
    operation_id = "save_to_drive",
    summary = "Save a file that Orbit holds (an attachment, page file, chat file or mail file) into a drive",
    params(("workspace_id" = String, Path)),
    request_body = SaveBody,
    responses((status = 201, description = "Save a file that Orbit holds (an attachment, page file, chat file or mail file) into a drive", body = DriveItemRecord))
)]
pub(crate) fn save_to_drive() {}

#[utoipa::path(
    patch,
    path = "/api/v1/workspaces/{workspace_id}/drive/items/{item_id}",
    operation_id = "rename_drive_item",
    summary = "Rename an item",
    params(("workspace_id" = String, Path), ("item_id" = String, Path)),
    request_body = RenameBody,
    responses((status = 200, description = "Rename an item", body = DriveItemRecord))
)]
pub(crate) fn rename_drive_item() {}

#[utoipa::path(
    post,
    path = "/api/v1/workspaces/{workspace_id}/drive/items/move",
    operation_id = "move_drive_items",
    summary = "Move up to 200 items into a folder or drive root",
    params(("workspace_id" = String, Path)),
    request_body = MoveBody,
    responses((status = 200, description = "Move up to 200 items into a folder or drive root", body = ItemList))
)]
pub(crate) fn move_drive_items() {}

#[utoipa::path(
    post,
    path = "/api/v1/workspaces/{workspace_id}/drive/items/{item_id}/copy",
    operation_id = "copy_drive_item",
    summary = "Copy an item (a folder with its subtree)",
    params(("workspace_id" = String, Path), ("item_id" = String, Path)),
    request_body = CopyBody,
    responses((status = 201, description = "Copy an item (a folder with its subtree)", body = DriveItemRecord))
)]
pub(crate) fn copy_drive_item() {}

#[utoipa::path(
    put,
    path = "/api/v1/workspaces/{workspace_id}/drive/items/{item_id}/star",
    operation_id = "star_drive_item",
    summary = "Star an item for the caller",
    params(("workspace_id" = String, Path), ("item_id" = String, Path)),
    responses((status = 204, description = "Star an item for the caller"))
)]
pub(crate) fn star_drive_item() {}

#[utoipa::path(
    delete,
    path = "/api/v1/workspaces/{workspace_id}/drive/items/{item_id}/star",
    operation_id = "unstar_drive_item",
    summary = "Remove the caller's star",
    params(("workspace_id" = String, Path), ("item_id" = String, Path)),
    responses((status = 204, description = "Remove the caller's star"))
)]
pub(crate) fn unstar_drive_item() {}

#[utoipa::path(
    post,
    path = "/api/v1/workspaces/{workspace_id}/drive/items/{item_id}/view",
    operation_id = "view_drive_item",
    summary = "Record that the caller opened an item (feeds Recent)",
    params(("workspace_id" = String, Path), ("item_id" = String, Path)),
    responses((status = 204, description = "Record that the caller opened an item (feeds Recent)"))
)]
pub(crate) fn view_drive_item() {}

#[utoipa::path(
    post,
    path = "/api/v1/workspaces/{workspace_id}/drive/items/trash",
    operation_id = "trash_drive_items",
    summary = "Move up to 100 items to the trash",
    params(("workspace_id" = String, Path)),
    request_body = TrashBody,
    responses((status = 200, description = "Move up to 100 items to the trash", body = ItemList))
)]
pub(crate) fn trash_drive_items() {}

#[utoipa::path(
    post,
    path = "/api/v1/workspaces/{workspace_id}/drive/items/{item_id}/restore",
    operation_id = "restore_drive_item",
    summary = "Restore an item from the trash",
    params(("workspace_id" = String, Path), ("item_id" = String, Path)),
    responses((status = 200, description = "Restore an item from the trash", body = DriveItemRecord))
)]
pub(crate) fn restore_drive_item() {}

#[utoipa::path(
    delete,
    path = "/api/v1/workspaces/{workspace_id}/drive/items/{item_id}",
    operation_id = "delete_drive_item",
    summary = "Delete a trashed item forever",
    params(("workspace_id" = String, Path), ("item_id" = String, Path)),
    responses((status = 204, description = "Delete a trashed item forever"))
)]
pub(crate) fn delete_drive_item() {}

#[utoipa::path(
    get,
    path = "/api/v1/workspaces/{workspace_id}/drive/drives/{drive_id}/trash",
    operation_id = "list_drive_trash",
    summary = "The trashed items of a drive",
    params(("workspace_id" = String, Path), ("drive_id" = String, Path)),
    responses((status = 200, description = "The trashed items of a drive", body = ItemList))
)]
pub(crate) fn list_drive_trash() {}

#[utoipa::path(
    delete,
    path = "/api/v1/workspaces/{workspace_id}/drive/drives/{drive_id}/trash",
    operation_id = "empty_drive_trash",
    summary = "Delete everything in a drive's trash forever",
    params(("workspace_id" = String, Path), ("drive_id" = String, Path)),
    responses((status = 204, description = "Delete everything in a drive's trash forever"))
)]
pub(crate) fn empty_drive_trash() {}

#[utoipa::path(
    get,
    path = "/api/v1/workspaces/{workspace_id}/drive/search",
    operation_id = "search_drive",
    summary = "Search the items the caller can open by name",
    params(("workspace_id" = String, Path), ("q" = Option<String>, Query, description = "Part of a name, without regard to case. May be empty when `kind` is set"), ("kind" = Option<String>, Query, description = "`folder`, `image`, `video`, `audio`, `pdf`, `text` or `other`"), ("drive_id" = Option<String>, Query, description = "Search one drive only"), ("cursor" = Option<String>, Query, description = "The `next_cursor` of the previous page"), ("limit" = Option<usize>, Query, description = "1 to 200")),
    responses((status = 200, description = "Search the items the caller can open by name", body = HitPage))
)]
pub(crate) fn search_drive() {}

#[utoipa::path(
    get,
    path = "/api/v1/workspaces/{workspace_id}/drive/recent",
    operation_id = "list_drive_recent",
    summary = "Items the caller opened lately",
    params(("workspace_id" = String, Path), ("limit" = Option<usize>, Query, description = "1 to 200")),
    responses((status = 200, description = "Items the caller opened lately", body = HitPage))
)]
pub(crate) fn list_drive_recent() {}

#[utoipa::path(
    get,
    path = "/api/v1/workspaces/{workspace_id}/drive/starred",
    operation_id = "list_drive_starred",
    summary = "Items the caller starred",
    params(("workspace_id" = String, Path), ("limit" = Option<usize>, Query, description = "1 to 200")),
    responses((status = 200, description = "Items the caller starred", body = HitPage))
)]
pub(crate) fn list_drive_starred() {}

#[utoipa::path(
    get,
    path = "/api/v1/workspaces/{workspace_id}/drive/items/{item_id}/access",
    operation_id = "get_drive_item_access",
    summary = "Who can open an item, and why",
    params(("workspace_id" = String, Path), ("item_id" = String, Path)),
    responses((status = 200, description = "Who can open an item, and why", body = AccessList))
)]
pub(crate) fn get_drive_item_access() {}

#[utoipa::path(
    put,
    path = "/api/v1/workspaces/{workspace_id}/drive/items/{item_id}/shares/{user_id}",
    operation_id = "set_drive_share",
    summary = "Share an item with a workspace member (never a guest)",
    params(("workspace_id" = String, Path), ("item_id" = String, Path), ("user_id" = String, Path)),
    request_body = SetShareBody,
    responses((status = 200, description = "Share an item with a workspace member (never a guest)", body = DriveShareRecord))
)]
pub(crate) fn set_drive_share() {}

#[utoipa::path(
    delete,
    path = "/api/v1/workspaces/{workspace_id}/drive/items/{item_id}/shares/{user_id}",
    operation_id = "remove_drive_share",
    summary = "Stop sharing an item with a member",
    params(("workspace_id" = String, Path), ("item_id" = String, Path), ("user_id" = String, Path)),
    responses((status = 204, description = "Stop sharing an item with a member"))
)]
pub(crate) fn remove_drive_share() {}

#[utoipa::path(
    get,
    path = "/api/v1/workspaces/{workspace_id}/drive/shared-with-me",
    operation_id = "list_drive_shared_with_me",
    summary = "Items others shared with the caller",
    params(("workspace_id" = String, Path), ("cursor" = Option<String>, Query, description = "The `next_cursor` of the previous page"), ("limit" = Option<usize>, Query, description = "1 to 200")),
    responses((status = 200, description = "Items others shared with the caller", body = ItemPage))
)]
pub(crate) fn list_drive_shared_with_me() {}

#[utoipa::path(
    get,
    path = "/api/v1/workspaces/{workspace_id}/drive/admin/drives",
    operation_id = "list_drive_admin_drives",
    summary = "Every shared drive of the workspace, for owners and admins",
    params(("workspace_id" = String, Path)),
    responses((status = 200, description = "Every shared drive of the workspace, for owners and admins", body = AdminDriveList))
)]
pub(crate) fn list_drive_admin_drives() {}

#[utoipa::path(
    get,
    path = "/api/v1/workspaces/{workspace_id}/drive/admin/orphans",
    operation_id = "list_drive_orphans",
    summary = "Personal drives of members who left, for owners and admins",
    params(("workspace_id" = String, Path)),
    responses((status = 200, description = "Personal drives of members who left, for owners and admins", body = OrphanList))
)]
pub(crate) fn list_drive_orphans() {}

#[utoipa::path(
    post,
    path = "/api/v1/workspaces/{workspace_id}/drive/admin/orphans/{drive_id}/transfer",
    operation_id = "transfer_drive_orphan",
    summary = "Move an orphaned personal drive's files to a member or a shared drive",
    params(("workspace_id" = String, Path), ("drive_id" = String, Path)),
    request_body = TransferBody,
    responses((status = 204, description = "Move an orphaned personal drive's files to a member or a shared drive"))
)]
pub(crate) fn transfer_drive_orphan() {}

#[utoipa::path(
    delete,
    path = "/api/v1/workspaces/{workspace_id}/drive/admin/orphans/{drive_id}",
    operation_id = "delete_drive_orphan",
    summary = "Delete an orphaned personal drive and its files",
    params(("workspace_id" = String, Path), ("drive_id" = String, Path)),
    responses((status = 204, description = "Delete an orphaned personal drive and its files"))
)]
pub(crate) fn delete_drive_orphan() {}

#[utoipa::path(
    get,
    path = "/api/v1/workspaces/{workspace_id}/drive/items/{item_id}/download",
    operation_id = "download_drive_item",
    summary = "The bytes of a file, with Range support",
    params(("workspace_id" = String, Path), ("item_id" = String, Path), ("inline" = Option<String>, Query, description = "`1`: show the file in the browser (only for types that are safe to show); otherwise it downloads"), ("Range" = String, Header, description = "`bytes=a-b`, `a-` or `-n`: one range. More than one range or another unit is ignored (the whole file is served)"), ("If-Range" = String, Header, description = "An ETag; a range is honoured only when it still matches")),
    responses((status = 200, description = "The whole file", body = DriveFileBytes, content_type = "application/octet-stream"), (status = 206, description = "The requested byte range (Content-Range)", body = DriveFileBytes, content_type = "application/octet-stream"), (status = 416, description = "The range cannot be satisfied (an empty file with a Range header always is); Content-Range: bytes */size"))
)]
pub(crate) fn download_drive_item() {}

#[utoipa::path(
    get,
    path = "/api/v1/workspaces/{workspace_id}/drive/items/{item_id}/zip",
    operation_id = "download_drive_zip",
    summary = "A folder as a streamed ZIP",
    params(("workspace_id" = String, Path), ("item_id" = String, Path)),
    responses((status = 200, description = "The ZIP stream", body = DriveZipBytes, content_type = "application/zip"))
)]
pub(crate) fn download_drive_zip() {}

#[utoipa::path(
    options,
    path = "/api/v1/workspaces/{workspace_id}/drive/uploads",
    operation_id = "drive_upload_options",
    summary = "The tus server's capabilities",
    params(("workspace_id" = String, Path)),
    responses((status = 204, description = "Tus-Version, Tus-Extension and Tus-Max-Size describe the server", headers(("Tus-Version" = String, description = "1.0.0"), ("Tus-Extension" = String, description = "The supported tus extensions"), ("Tus-Max-Size" = String, description = "The per-file size limit in bytes"), ("Tus-Resumable" = String, description = "1.0.0"))))
)]
pub(crate) fn drive_upload_options() {}

#[utoipa::path(
    post,
    path = "/api/v1/workspaces/{workspace_id}/drive/uploads",
    operation_id = "create_drive_upload",
    summary = "Start a resumable upload (tus creation)",
    params(("workspace_id" = String, Path), ("Tus-Resumable" = String, Header, description = "`1.0.0`; any other version gets 412 with a `Tus-Version` header"), ("Upload-Length" = String, Header, description = "The file's size in bytes (required; deferred length is not supported)"), ("Upload-Metadata" = String, Header, description = "tus metadata, `key base64(value)` pairs: `drive_id` (required), `parent_id`, `name` (required) and `type` (a media type)")),
    responses((status = 201, description = "The upload exists; Location is its URL", headers(("Location" = String, description = "The upload's URL"), ("Upload-Offset" = String, description = "0 (an empty file is complete at once)"), ("Upload-Expires" = String, description = "When an interrupted upload is discarded (24 h)"), ("Orbit-Item-Id" = String, description = "The new item, once the upload is complete (an empty file)"), ("Tus-Resumable" = String, description = "1.0.0"))), (status = 400, description = "invalid_header, invalid_upload_metadata, upload_length_required or upload_defer_length_unsupported", body = DriveProblem, content_type = "application/problem+json"), (status = 413, description = "upload_length_exceeded or drive_file_too_large: over the per-file limit", body = DriveProblem, content_type = "application/problem+json"), (status = 507, description = "storage_quota_exceeded: the file does not fit in the workspace quota", body = DriveProblem, content_type = "application/problem+json"), (status = 412, description = "Tus-Resumable is missing or not 1.0.0; the response has a Tus-Version header"))
)]
pub(crate) fn create_drive_upload() {}

#[utoipa::path(
    head,
    path = "/api/v1/workspaces/{workspace_id}/drive/uploads/{upload_id}",
    operation_id = "get_drive_upload",
    summary = "The offset of an upload, to resume it",
    params(("workspace_id" = String, Path), ("upload_id" = String, Path), ("Tus-Resumable" = String, Header, description = "`1.0.0`; any other version gets 412 with a `Tus-Version` header")),
    responses((status = 200, description = "The current offset and length", headers(("Upload-Offset" = String, description = "Bytes stored so far"), ("Upload-Length" = String, description = "The file's size in bytes"), ("Upload-Expires" = String, description = "When the upload is discarded"), ("Cache-Control" = String, description = "no-store"), ("Orbit-Item-Id" = String, description = "The item, once the upload is complete"), ("Tus-Resumable" = String, description = "1.0.0"))), (status = 412, description = "Tus-Resumable is missing or not 1.0.0; the response has a Tus-Version header"))
)]
pub(crate) fn get_drive_upload() {}

#[utoipa::path(
    patch,
    path = "/api/v1/workspaces/{workspace_id}/drive/uploads/{upload_id}",
    operation_id = "append_drive_upload",
    summary = "Send the next bytes of an upload",
    params(("workspace_id" = String, Path), ("upload_id" = String, Path), ("Tus-Resumable" = String, Header, description = "`1.0.0`; any other version gets 412 with a `Tus-Version` header"), ("Upload-Offset" = String, Header, description = "The offset where these bytes start; it must equal the stored offset"), ("Content-Type" = String, Header, description = "`application/offset+octet-stream`")),
    request_body(content = DriveUploadBytes, content_type = "application/offset+octet-stream"),
    responses((status = 204, description = "The bytes were stored; Upload-Offset is the new offset", headers(("Upload-Offset" = String, description = "The new offset"), ("Upload-Expires" = String, description = "When the upload is discarded"), ("Orbit-Item-Id" = String, description = "The item, once the last byte arrived"), ("Tus-Resumable" = String, description = "1.0.0"))), (status = 400, description = "invalid_header, upload_offset_required, upload_body_incomplete, part_too_small or too_many_parts", body = DriveProblem, content_type = "application/problem+json"), (status = 409, description = "upload_offset_mismatch, upload_busy or upload_complete", body = DriveProblem, content_type = "application/problem+json"), (status = 413, description = "upload_length_exceeded: the bytes go past the declared length", body = DriveProblem, content_type = "application/problem+json"), (status = 412, description = "Tus-Resumable is missing or not 1.0.0; the response has a Tus-Version header"), (status = 415, description = "unsupported_media_type: use application/offset+octet-stream", body = DriveProblem, content_type = "application/problem+json"), (status = 423, description = "upload_locked: the upload is being completed; retry shortly", body = DriveProblem, content_type = "application/problem+json"), (status = 507, description = "storage_quota_exceeded", body = DriveProblem, content_type = "application/problem+json"))
)]
pub(crate) fn append_drive_upload() {}

#[utoipa::path(
    delete,
    path = "/api/v1/workspaces/{workspace_id}/drive/uploads/{upload_id}",
    operation_id = "delete_drive_upload",
    summary = "Cancel an upload (tus termination)",
    params(("workspace_id" = String, Path), ("upload_id" = String, Path), ("Tus-Resumable" = String, Header, description = "`1.0.0`; any other version gets 412 with a `Tus-Version` header")),
    responses((status = 204, description = "The upload and its stored bytes are gone", headers(("Tus-Resumable" = String, description = "1.0.0"))), (status = 412, description = "Tus-Resumable is missing or not 1.0.0; the response has a Tus-Version header"), (status = 423, description = "upload_locked: the upload is being completed", body = DriveProblem, content_type = "application/problem+json"))
)]
pub(crate) fn delete_drive_upload() {}

#[utoipa::path(
    get,
    path = "/api/public/v1/workspaces/{workspace_id}/drive/drives",
    operation_id = "public_list_drives",
    tag = "public-api",
    summary = "The drives the caller can open (scope `drive:read`)",
    params(("workspace_id" = String, Path)),
    responses((status = 200, description = "The drives the caller can open (scope `drive:read`)", body = DriveList))
)]
pub(crate) fn public_list_drives() {}

#[utoipa::path(
    get,
    path = "/api/public/v1/workspaces/{workspace_id}/drive/drives/personal",
    operation_id = "public_get_personal_drive",
    tag = "public-api",
    summary = "The caller's My Drive (created on first use) (scope `drive:read`)",
    params(("workspace_id" = String, Path)),
    responses((status = 200, description = "The caller's My Drive (created on first use) (scope `drive:read`)", body = DriveRecord))
)]
pub(crate) fn public_get_personal_drive() {}

#[utoipa::path(
    get,
    path = "/api/public/v1/workspaces/{workspace_id}/drive/drives/{drive_id}/items",
    operation_id = "public_list_drive_items",
    tag = "public-api",
    summary = "One page of a folder (scope `drive:read`)",
    params(("workspace_id" = String, Path), ("drive_id" = String, Path), ("parent_id" = Option<String>, Query, description = "The folder to list; absent: the drive root"), ("cursor" = Option<String>, Query, description = "The `next_cursor` of the previous page"), ("sort" = Option<String>, Query, description = "`name` (default), `modified` or `size`. Folders come first"), ("desc" = Option<bool>, Query, description = "Sort descending"), ("limit" = Option<usize>, Query, description = "1 to 200")),
    responses((status = 200, description = "One page of a folder (scope `drive:read`)", body = ItemPage))
)]
pub(crate) fn public_list_drive_items() {}

#[utoipa::path(
    get,
    path = "/api/public/v1/workspaces/{workspace_id}/drive/items/{item_id}",
    operation_id = "public_get_drive_item",
    tag = "public-api",
    summary = "An item with its path and the caller's role (scope `drive:read`)",
    params(("workspace_id" = String, Path), ("item_id" = String, Path)),
    responses((status = 200, description = "An item with its path and the caller's role (scope `drive:read`)", body = ItemView))
)]
pub(crate) fn public_get_drive_item() {}

#[utoipa::path(
    post,
    path = "/api/public/v1/workspaces/{workspace_id}/drive/folders",
    operation_id = "public_create_drive_folder",
    tag = "public-api",
    summary = "Create a folder (scope `drive:write`)",
    params(("workspace_id" = String, Path)),
    request_body = CreateFolderBody,
    responses((status = 201, description = "Create a folder (scope `drive:write`)", body = DriveItemRecord))
)]
pub(crate) fn public_create_drive_folder() {}

#[utoipa::path(
    patch,
    path = "/api/public/v1/workspaces/{workspace_id}/drive/items/{item_id}",
    operation_id = "public_rename_drive_item",
    tag = "public-api",
    summary = "Rename an item (scope `drive:write`)",
    params(("workspace_id" = String, Path), ("item_id" = String, Path)),
    request_body = RenameBody,
    responses((status = 200, description = "Rename an item (scope `drive:write`)", body = DriveItemRecord))
)]
pub(crate) fn public_rename_drive_item() {}

#[utoipa::path(
    post,
    path = "/api/public/v1/workspaces/{workspace_id}/drive/items/move",
    operation_id = "public_move_drive_items",
    tag = "public-api",
    summary = "Move up to 200 items into a folder or drive root (scope `drive:write`)",
    params(("workspace_id" = String, Path)),
    request_body = MoveBody,
    responses((status = 200, description = "Move up to 200 items into a folder or drive root (scope `drive:write`)", body = ItemList))
)]
pub(crate) fn public_move_drive_items() {}

#[utoipa::path(
    post,
    path = "/api/public/v1/workspaces/{workspace_id}/drive/items/{item_id}/copy",
    operation_id = "public_copy_drive_item",
    tag = "public-api",
    summary = "Copy an item (a folder with its subtree) (scope `drive:write`)",
    params(("workspace_id" = String, Path), ("item_id" = String, Path)),
    request_body = CopyBody,
    responses((status = 201, description = "Copy an item (a folder with its subtree) (scope `drive:write`)", body = DriveItemRecord))
)]
pub(crate) fn public_copy_drive_item() {}

#[utoipa::path(
    post,
    path = "/api/public/v1/workspaces/{workspace_id}/drive/items/trash",
    operation_id = "public_trash_drive_items",
    tag = "public-api",
    summary = "Move up to 100 items to the trash (scope `drive:write`)",
    params(("workspace_id" = String, Path)),
    request_body = TrashBody,
    responses((status = 200, description = "Move up to 100 items to the trash (scope `drive:write`)", body = ItemList))
)]
pub(crate) fn public_trash_drive_items() {}

#[utoipa::path(
    post,
    path = "/api/public/v1/workspaces/{workspace_id}/drive/items/{item_id}/restore",
    operation_id = "public_restore_drive_item",
    tag = "public-api",
    summary = "Restore an item from the trash (scope `drive:write`)",
    params(("workspace_id" = String, Path), ("item_id" = String, Path)),
    responses((status = 200, description = "Restore an item from the trash (scope `drive:write`)", body = DriveItemRecord))
)]
pub(crate) fn public_restore_drive_item() {}

#[utoipa::path(
    get,
    path = "/api/public/v1/workspaces/{workspace_id}/drive/drives/{drive_id}/trash",
    operation_id = "public_list_drive_trash",
    tag = "public-api",
    summary = "The trashed items of a drive (scope `drive:read`)",
    params(("workspace_id" = String, Path), ("drive_id" = String, Path)),
    responses((status = 200, description = "The trashed items of a drive (scope `drive:read`)", body = ItemList))
)]
pub(crate) fn public_list_drive_trash() {}

#[utoipa::path(
    get,
    path = "/api/public/v1/workspaces/{workspace_id}/drive/search",
    operation_id = "public_search_drive",
    tag = "public-api",
    summary = "Search the items the caller can open by name (scope `drive:read`)",
    params(("workspace_id" = String, Path), ("q" = Option<String>, Query, description = "Part of a name, without regard to case. May be empty when `kind` is set"), ("kind" = Option<String>, Query, description = "`folder`, `image`, `video`, `audio`, `pdf`, `text` or `other`"), ("drive_id" = Option<String>, Query, description = "Search one drive only"), ("cursor" = Option<String>, Query, description = "The `next_cursor` of the previous page"), ("limit" = Option<usize>, Query, description = "1 to 200")),
    responses((status = 200, description = "Search the items the caller can open by name (scope `drive:read`)", body = HitPage))
)]
pub(crate) fn public_search_drive() {}

#[utoipa::path(
    get,
    path = "/api/public/v1/workspaces/{workspace_id}/drive/recent",
    operation_id = "public_list_drive_recent",
    tag = "public-api",
    summary = "Items the caller opened lately (scope `drive:read`)",
    params(("workspace_id" = String, Path), ("limit" = Option<usize>, Query, description = "1 to 200")),
    responses((status = 200, description = "Items the caller opened lately (scope `drive:read`)", body = HitPage))
)]
pub(crate) fn public_list_drive_recent() {}

#[utoipa::path(
    get,
    path = "/api/public/v1/workspaces/{workspace_id}/drive/starred",
    operation_id = "public_list_drive_starred",
    tag = "public-api",
    summary = "Items the caller starred (scope `drive:read`)",
    params(("workspace_id" = String, Path), ("limit" = Option<usize>, Query, description = "1 to 200")),
    responses((status = 200, description = "Items the caller starred (scope `drive:read`)", body = HitPage))
)]
pub(crate) fn public_list_drive_starred() {}

#[utoipa::path(
    get,
    path = "/api/public/v1/workspaces/{workspace_id}/drive/items/{item_id}/download",
    operation_id = "public_download_drive_item",
    tag = "public-api",
    summary = "The bytes of a file, with Range support (scope `drive:read`)",
    params(("workspace_id" = String, Path), ("item_id" = String, Path), ("inline" = Option<String>, Query, description = "`1`: show the file in the browser (only for types that are safe to show); otherwise it downloads"), ("Range" = String, Header, description = "`bytes=a-b`, `a-` or `-n`: one range. More than one range or another unit is ignored (the whole file is served)"), ("If-Range" = String, Header, description = "An ETag; a range is honoured only when it still matches")),
    responses((status = 200, description = "The whole file", body = DriveFileBytes, content_type = "application/octet-stream"), (status = 206, description = "The requested byte range (Content-Range)", body = DriveFileBytes, content_type = "application/octet-stream"), (status = 416, description = "The range cannot be satisfied (an empty file with a Range header always is); Content-Range: bytes */size"))
)]
pub(crate) fn public_download_drive_item() {}

#[utoipa::path(
    get,
    path = "/api/public/v1/workspaces/{workspace_id}/drive/items/{item_id}/zip",
    operation_id = "public_download_drive_zip",
    tag = "public-api",
    summary = "A folder as a streamed ZIP (scope `drive:read`)",
    params(("workspace_id" = String, Path), ("item_id" = String, Path)),
    responses((status = 200, description = "The ZIP stream", body = DriveZipBytes, content_type = "application/zip"))
)]
pub(crate) fn public_download_drive_zip() {}

#[utoipa::path(
    options,
    path = "/api/public/v1/workspaces/{workspace_id}/drive/uploads",
    operation_id = "public_drive_upload_options",
    tag = "public-api",
    summary = "The tus server's capabilities (scope `drive:read`)",
    params(("workspace_id" = String, Path)),
    responses((status = 204, description = "Tus-Version, Tus-Extension and Tus-Max-Size describe the server", headers(("Tus-Version" = String, description = "1.0.0"), ("Tus-Extension" = String, description = "The supported tus extensions"), ("Tus-Max-Size" = String, description = "The per-file size limit in bytes"), ("Tus-Resumable" = String, description = "1.0.0"))))
)]
pub(crate) fn public_drive_upload_options() {}

#[utoipa::path(
    post,
    path = "/api/public/v1/workspaces/{workspace_id}/drive/uploads",
    operation_id = "public_create_drive_upload",
    tag = "public-api",
    summary = "Start a resumable upload (tus creation) (scope `drive:write`)",
    params(("workspace_id" = String, Path), ("Tus-Resumable" = String, Header, description = "`1.0.0`; any other version gets 412 with a `Tus-Version` header"), ("Upload-Length" = String, Header, description = "The file's size in bytes (required; deferred length is not supported)"), ("Upload-Metadata" = String, Header, description = "tus metadata, `key base64(value)` pairs: `drive_id` (required), `parent_id`, `name` (required) and `type` (a media type)")),
    responses((status = 201, description = "The upload exists; Location is its URL", headers(("Location" = String, description = "The upload's URL"), ("Upload-Offset" = String, description = "0 (an empty file is complete at once)"), ("Upload-Expires" = String, description = "When an interrupted upload is discarded (24 h)"), ("Orbit-Item-Id" = String, description = "The new item, once the upload is complete (an empty file)"), ("Tus-Resumable" = String, description = "1.0.0"))), (status = 400, description = "invalid_header, invalid_upload_metadata, upload_length_required or upload_defer_length_unsupported", body = DriveProblem, content_type = "application/problem+json"), (status = 413, description = "upload_length_exceeded or drive_file_too_large: over the per-file limit", body = DriveProblem, content_type = "application/problem+json"), (status = 507, description = "storage_quota_exceeded: the file does not fit in the workspace quota", body = DriveProblem, content_type = "application/problem+json"), (status = 412, description = "Tus-Resumable is missing or not 1.0.0; the response has a Tus-Version header"))
)]
pub(crate) fn public_create_drive_upload() {}

#[utoipa::path(
    head,
    path = "/api/public/v1/workspaces/{workspace_id}/drive/uploads/{upload_id}",
    operation_id = "public_get_drive_upload",
    tag = "public-api",
    summary = "The offset of an upload, to resume it (scope `drive:write`)",
    params(("workspace_id" = String, Path), ("upload_id" = String, Path), ("Tus-Resumable" = String, Header, description = "`1.0.0`; any other version gets 412 with a `Tus-Version` header")),
    responses((status = 200, description = "The current offset and length", headers(("Upload-Offset" = String, description = "Bytes stored so far"), ("Upload-Length" = String, description = "The file's size in bytes"), ("Upload-Expires" = String, description = "When the upload is discarded"), ("Cache-Control" = String, description = "no-store"), ("Orbit-Item-Id" = String, description = "The item, once the upload is complete"), ("Tus-Resumable" = String, description = "1.0.0"))), (status = 412, description = "Tus-Resumable is missing or not 1.0.0; the response has a Tus-Version header"))
)]
pub(crate) fn public_get_drive_upload() {}

#[utoipa::path(
    patch,
    path = "/api/public/v1/workspaces/{workspace_id}/drive/uploads/{upload_id}",
    operation_id = "public_append_drive_upload",
    tag = "public-api",
    summary = "Send the next bytes of an upload (scope `drive:write`)",
    params(("workspace_id" = String, Path), ("upload_id" = String, Path), ("Tus-Resumable" = String, Header, description = "`1.0.0`; any other version gets 412 with a `Tus-Version` header"), ("Upload-Offset" = String, Header, description = "The offset where these bytes start; it must equal the stored offset"), ("Content-Type" = String, Header, description = "`application/offset+octet-stream`")),
    request_body(content = DriveUploadBytes, content_type = "application/offset+octet-stream"),
    responses((status = 204, description = "The bytes were stored; Upload-Offset is the new offset", headers(("Upload-Offset" = String, description = "The new offset"), ("Upload-Expires" = String, description = "When the upload is discarded"), ("Orbit-Item-Id" = String, description = "The item, once the last byte arrived"), ("Tus-Resumable" = String, description = "1.0.0"))), (status = 400, description = "invalid_header, upload_offset_required, upload_body_incomplete, part_too_small or too_many_parts", body = DriveProblem, content_type = "application/problem+json"), (status = 409, description = "upload_offset_mismatch, upload_busy or upload_complete", body = DriveProblem, content_type = "application/problem+json"), (status = 413, description = "upload_length_exceeded: the bytes go past the declared length", body = DriveProblem, content_type = "application/problem+json"), (status = 412, description = "Tus-Resumable is missing or not 1.0.0; the response has a Tus-Version header"), (status = 415, description = "unsupported_media_type: use application/offset+octet-stream", body = DriveProblem, content_type = "application/problem+json"), (status = 423, description = "upload_locked: the upload is being completed; retry shortly", body = DriveProblem, content_type = "application/problem+json"), (status = 507, description = "storage_quota_exceeded", body = DriveProblem, content_type = "application/problem+json"))
)]
pub(crate) fn public_append_drive_upload() {}

#[utoipa::path(
    delete,
    path = "/api/public/v1/workspaces/{workspace_id}/drive/uploads/{upload_id}",
    operation_id = "public_delete_drive_upload",
    tag = "public-api",
    summary = "Cancel an upload (tus termination) (scope `drive:write`)",
    params(("workspace_id" = String, Path), ("upload_id" = String, Path), ("Tus-Resumable" = String, Header, description = "`1.0.0`; any other version gets 412 with a `Tus-Version` header")),
    responses((status = 204, description = "The upload and its stored bytes are gone", headers(("Tus-Resumable" = String, description = "1.0.0"))), (status = 412, description = "Tus-Resumable is missing or not 1.0.0; the response has a Tus-Version header"), (status = 423, description = "upload_locked: the upload is being completed", body = DriveProblem, content_type = "application/problem+json"))
)]
pub(crate) fn public_delete_drive_upload() {}
