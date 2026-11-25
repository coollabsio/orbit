//! Drive changes on the live hub. Each event goes only to the users who can see the drive; the clients patch
//! their query caches. The workspace-changed event comes from the audit row that each change records.

use orbit_platform::{Database, Id};
use serde_json::{Value, json};

use crate::live::{LiveHub, NewEvent, Recipients};

/// What changed.
#[derive(Clone, Copy, Debug)]
pub(crate) enum DriveChange {
    /// A drive appeared, or the user gained access to it.
    DriveCreated(Id),
    /// A drive was renamed, re-iconed or linked to another project.
    DriveUpdated(Id),
    /// The members of a drive changed.
    DriveMembersChanged(Id),
    /// A drive went to the trash, or the user lost access to it.
    DriveRemoved(Id),
}

impl DriveChange {
    #[must_use]
    pub(crate) fn as_str(self) -> &'static str {
        match self {
            Self::DriveCreated(_) => "drive_created",
            Self::DriveUpdated(_) => "drive_updated",
            Self::DriveMembersChanged(_) => "drive_members_changed",
            Self::DriveRemoved(_) => "drive_removed",
        }
    }

    fn event(self) -> Value {
        let (Self::DriveCreated(drive_id)
        | Self::DriveUpdated(drive_id)
        | Self::DriveMembersChanged(drive_id)
        | Self::DriveRemoved(drive_id)) = self;
        json!({ "type": self.as_str(), "drive_id": drive_id.to_string() })
    }
}

/// Publishes `change` to `recipients` after the change committed. A failure is logged: the change stands, and
/// the clients refetch when they reconnect.
pub(crate) async fn publish(
    database: &Database,
    workspace_id: Id,
    recipients: Vec<Id>,
    change: DriveChange,
) {
    if recipients.is_empty() {
        return;
    }
    let event = NewEvent {
        recipients: Recipients::Users(recipients),
        topic: "drive",
        event: change.event(),
    };
    if let Err(error) = LiveHub::of(database).publish(workspace_id, &[event]).await {
        tracing::warn!(%error, "could not publish a drive event");
    }
}
