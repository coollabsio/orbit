mod drive_fixture;

use drive_fixture::Fixture;
use orbit_platform::{Id, TimestampMillis};

async fn count(fixture: &Fixture, table: &str) -> i64 {
    let sql = match table {
        "drives" => "SELECT COUNT(*) FROM drives",
        "drive_items" => "SELECT COUNT(*) FROM drive_items",
        "drive_shares" => "SELECT COUNT(*) FROM drive_shares",
        "drive_uploads" => "SELECT COUNT(*) FROM drive_uploads",
        other => panic!("no count query for {other}"),
    };
    sqlx::query_scalar(sql)
        .fetch_one(fixture.db().pool())
        .await
        .unwrap()
}

#[tokio::test]
async fn migration_creates_drive_tables() {
    let fixture = Fixture::new().await;
    for table in ["drives", "drive_items", "drive_shares", "drive_uploads"] {
        assert_eq!(count(&fixture, table).await, 0, "{table}");
    }

    let now = TimestampMillis::now().as_millis();
    let drive_id = Id::new_v7().to_string();
    let item_id = Id::new_v7().to_string();
    let pool = fixture.db().pool();
    sqlx::query(
        "INSERT INTO drives (id, workspace_id, kind, owner_user_id, created_by, created_at, updated_at, version) \
         VALUES ($1, $2, 'personal', $3, $3, $4, $4, 0)",
    )
    .bind(&drive_id)
    .bind(&fixture.workspace_id)
    .bind(&fixture.owner.id)
    .bind(now)
    .execute(pool)
    .await
    .unwrap();
    sqlx::query(
        "INSERT INTO drive_items (id, workspace_id, drive_id, kind, name, name_key, created_by, updated_by, \
         created_at, updated_at, version) VALUES ($1, $2, $3, 'folder', 'Docs', 'docs', $4, $4, $5, $5, 0)",
    )
    .bind(&item_id)
    .bind(&fixture.workspace_id)
    .bind(&drive_id)
    .bind(&fixture.owner.id)
    .bind(now)
    .execute(pool)
    .await
    .unwrap();
    sqlx::query(
        "INSERT INTO notifications (id, workspace_id, recipient_user_id, actor_user_id, kind, drive_item_id, \
         dedupe_key, created_at) VALUES ($1, $2, $3, $3, 'drive_shared', $4, 'drive-test', $5)",
    )
    .bind(Id::new_v7().to_string())
    .bind(&fixture.workspace_id)
    .bind(&fixture.owner.id)
    .bind(&item_id)
    .bind(now)
    .execute(pool)
    .await
    .unwrap();
    assert_eq!(count(&fixture, "drives").await, 1);
}
