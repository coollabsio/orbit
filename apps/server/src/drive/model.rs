//! The records that the Drive API returns. Timestamps serialise as RFC 3339.

use orbit_platform::{Id, TimestampMillis};
use serde::Serialize;
use utoipa::ToSchema;

use super::access::DriveRole;

/// A personal ("My Drive") or shared drive.
#[derive(Clone, Debug, Serialize, ToSchema)]
#[schema(as = Drive)]
pub struct DriveRecord {
    #[schema(value_type = String)]
    pub id: Id,
    #[schema(value_type = String)]
    pub workspace_id: Id,
    /// `personal` or `shared`.
    pub kind: String,
    /// The owner of a personal drive; `null` for a shared drive.
    #[schema(value_type = Option<String>, required = true)]
    pub owner_user_id: Option<Id>,
    /// The name of a shared drive; `null` for a personal drive.
    #[schema(required = true)]
    pub name: Option<String>,
    #[schema(required = true)]
    pub icon: Option<String>,
    /// The project a shared drive is linked to.
    #[schema(value_type = Option<String>, required = true)]
    pub project_id: Option<Id>,
    #[schema(value_type = String)]
    pub created_by: Id,
    #[schema(value_type = String, format = DateTime)]
    pub created_at: TimestampMillis,
    #[schema(value_type = String, format = DateTime)]
    pub updated_at: TimestampMillis,
    #[schema(value_type = Option<String>, format = DateTime, required = true)]
    pub deleted_at: Option<TimestampMillis>,
    /// Changes with every rename, icon or project change; send it back as `expected_version`.
    pub version: u64,
    /// The caller's role on the drive: `owner` (personal), `manager`, `editor`, `commenter` or `viewer`.
    #[schema(value_type = Option<String>, required = true)]
    pub role: Option<DriveRole>,
}

/// A user's explicit role on a shared drive.
#[derive(Clone, Debug, Serialize, ToSchema)]
#[schema(as = DriveMember)]
pub struct DriveMemberRecord {
    #[schema(value_type = String)]
    pub drive_id: Id,
    #[schema(value_type = String)]
    pub user_id: Id,
    #[schema(value_type = String)]
    pub role: String,
    #[schema(value_type = String)]
    pub added_by: Id,
    #[schema(value_type = String, format = DateTime)]
    pub created_at: TimestampMillis,
}

/// A folder or a file of a drive.
// Returned by the item routes of a later step.
#[allow(dead_code)]
#[derive(Clone, Debug, Serialize, ToSchema)]
#[schema(as = DriveItem)]
pub struct DriveItemRecord {
    #[schema(value_type = String)]
    pub id: Id,
    #[schema(value_type = String)]
    pub drive_id: Id,
    /// `null` for an item at the drive root.
    #[schema(value_type = Option<String>, required = true)]
    pub parent_id: Option<Id>,
    pub kind: String,
    pub name: String,
    #[schema(required = true)]
    pub media_type: Option<String>,
    pub byte_size: i64,
    pub status: String,
    #[schema(value_type = String)]
    pub created_by: Id,
    #[schema(value_type = String)]
    pub updated_by: Id,
    #[schema(value_type = String, format = DateTime)]
    pub created_at: TimestampMillis,
    #[schema(value_type = String, format = DateTime)]
    pub updated_at: TimestampMillis,
    #[schema(value_type = Option<String>, format = DateTime, required = true)]
    pub trashed_at: Option<TimestampMillis>,
    pub version: u64,
    /// The caller's role on the item: `viewer`, `commenter`, `editor`, `manager` or `owner`.
    #[schema(value_type = Option<String>, required = true)]
    pub role: Option<DriveRole>,
}

/// An item shared with one user.
// Returned by the share routes of a later step.
#[allow(dead_code)]
#[derive(Clone, Debug, Serialize, ToSchema)]
#[schema(as = DriveShare)]
pub struct DriveShareRecord {
    #[schema(value_type = String)]
    pub item_id: Id,
    #[schema(value_type = String)]
    pub user_id: Id,
    #[schema(value_type = String)]
    pub role: String,
    #[schema(value_type = String)]
    pub shared_by: Id,
    #[schema(value_type = String, format = DateTime)]
    pub created_at: TimestampMillis,
}
