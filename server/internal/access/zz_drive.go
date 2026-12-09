package access

import "fmt"

// Drive's SQL conditions that other domains need too: the inbox (tasks), the push of inbox notices (push) and Drive
// itself. They bind nothing; the arguments are SQL expressions of the outer query.

// DriveLinkedProjectSQL is the SQL condition "the user userIDSQL sees the project projectIDSQL that a shared drive
// is linked to, and the project is not in the trash" (linked_project_sql).
func DriveLinkedProjectSQL(projectIDSQL, userIDSQL string) string {
	return fmt.Sprintf("(EXISTS (SELECT 1 FROM projects AS linked_project WHERE linked_project.id = %s "+
		"AND linked_project.deleted_at IS NULL) AND %s)", projectIDSQL, UserSeesProjectSQL(projectIDSQL, userIDSQL))
}

// UserSeesDriveItemSQL is the SQL condition for the inbox: the user userSQL still has access to the drive item
// itemSQL (a role on its drive, or a share on it or an ancestor). It hides the notice of a share that was
// withdrawn (user_sees_item_sql).
func UserSeesDriveItemSQL(itemSQL, userSQL string) string {
	linked := DriveLinkedProjectSQL("notice_drive.project_id", userSQL)
	return fmt.Sprintf("EXISTS (WITH RECURSIVE notice_chain(id, parent_id, depth) AS ( "+
		"SELECT id, parent_id, 0 FROM drive_items WHERE id = %[1]s "+
		"UNION ALL "+
		"SELECT parent.id, parent.parent_id, notice_chain.depth + 1 FROM drive_items AS parent "+
		"JOIN notice_chain ON parent.id = notice_chain.parent_id WHERE notice_chain.depth < 1000) "+
		"SELECT 1 FROM drive_items AS notice_item "+
		"JOIN drives AS notice_drive ON notice_drive.id = notice_item.drive_id "+
		"WHERE notice_item.id = %[1]s AND notice_drive.deleted_at IS NULL "+
		"AND EXISTS (SELECT 1 FROM memberships AS notice_member "+
		"WHERE notice_member.workspace_id = notice_drive.workspace_id AND notice_member.user_id = %[2]s "+
		"AND notice_member.role <> 'guest') AND ( "+
		"(notice_drive.kind = 'personal' AND notice_drive.owner_user_id = %[2]s) "+
		"OR (notice_drive.kind = 'shared' AND EXISTS (SELECT 1 FROM drive_members "+
		"WHERE drive_members.drive_id = notice_drive.id AND drive_members.user_id = %[2]s)) "+
		"OR (notice_drive.kind = 'shared' AND notice_drive.project_id IS NOT NULL AND %[3]s) "+
		"OR EXISTS (SELECT 1 FROM drive_shares JOIN notice_chain ON notice_chain.id = drive_shares.item_id "+
		"WHERE drive_shares.user_id = %[2]s)))", itemSQL, userSQL, linked)
}

// UserInDriveSQL is the SQL condition for the inbox: the user userSQL still has a role on the shared drive driveSQL
// (user_in_drive_sql).
func UserInDriveSQL(driveSQL, userSQL string) string {
	linked := DriveLinkedProjectSQL("notice_drive.project_id", userSQL)
	return fmt.Sprintf("EXISTS (SELECT 1 FROM drives AS notice_drive WHERE notice_drive.id = %[1]s "+
		"AND notice_drive.kind = 'shared' AND notice_drive.deleted_at IS NULL "+
		"AND EXISTS (SELECT 1 FROM memberships AS notice_member "+
		"WHERE notice_member.workspace_id = notice_drive.workspace_id AND notice_member.user_id = %[2]s "+
		"AND notice_member.role <> 'guest') AND ( "+
		"EXISTS (SELECT 1 FROM drive_members WHERE drive_members.drive_id = notice_drive.id "+
		"AND drive_members.user_id = %[2]s) "+
		"OR (notice_drive.project_id IS NOT NULL AND %[3]s)))", driveSQL, userSQL, linked)
}
