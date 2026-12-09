package tasks

import (
	"context"
	"errors"
	"testing"

	"github.com/coollabsio/orbit/server/internal/collab/doc"
	"github.com/coollabsio/orbit/server/internal/platform/db"
	"github.com/coollabsio/orbit/server/internal/platform/id"
	"github.com/coollabsio/orbit/server/internal/platform/timestamp"
	"github.com/coollabsio/orbit/server/internal/testdb"
)

func mentionBlocks(t *testing.T, users ...id.ID) []any {
	t.Helper()
	content := `[{"type":"text","text":"hi ","styles":{}}`
	for _, user := range users {
		content += `,{"type":"mention","props":{"userId":"` + user.String() + `","name":"x"}}`
	}
	blocks, err := doc.ParseBlocks([]byte(`[{"type":"paragraph","props":{},"content":` + content + `],"children":[]}]`))
	if err != nil {
		t.Fatal(err)
	}
	return blocks
}

func countRows(t *testing.T, database *db.Database, query string, args ...any) int64 {
	t.Helper()
	var count int64
	if err := database.Pool().QueryRowContext(context.Background(), query, args...).Scan(&count); err != nil {
		t.Fatal(err)
	}
	return count
}

func expectErr(t *testing.T, err, want error) {
	t.Helper()
	if !errors.Is(err, want) {
		t.Fatalf("error = %v, want %v", err, want)
	}
}

func expectInvalid(t *testing.T, err error, field string) {
	t.Helper()
	var invalid *InvalidError
	if !errors.As(err, &invalid) || invalid.Field != field {
		t.Fatalf("error = %v, want Invalid(%s)", err, field)
	}
}

func TestCommentsAreScopedVersionedPagedAndHardDeleted(t *testing.T) {
	testdb.EachBackend(t, func(t *testing.T, database *db.Database) {
		f := setup(t, database)
		ctx, store := context.Background(), NewStore(database)
		now := timestamp.Now()
		var ids []id.ID
		for i, body := range []string{"  first  ", "second", "third"} {
			comment, err := store.CreateComment(ctx, f.ws, f.a, f.owner, nil, MarkdownContent(body, nil), "r", now+timestamp.Millis(i))
			if err != nil {
				t.Fatal(err)
			}
			ids = append(ids, comment.ID)
			if i == 0 && (comment.Body != "first" || len(comment.BodyJSON) != 1 || !comment.CanEdit || !comment.CanDelete) {
				t.Fatalf("first comment = %+v", comment)
			}
		}
		page, err := store.Comments(ctx, f.ws, f.a, f.member, nil, 2)
		if err != nil {
			t.Fatal(err)
		}
		if len(page.Items) != 2 || page.Items[0].ID != ids[0] || page.NextCursor == nil || page.Items[0].CanEdit {
			t.Fatalf("first page = %+v", page)
		}
		next, err := store.Comments(ctx, f.ws, f.a, f.member, page.NextCursor, 2)
		if err != nil || len(next.Items) != 1 || next.Items[0].ID != ids[2] || next.NextCursor != nil {
			t.Fatalf("second page = %+v, %v", next, err)
		}
		// a cursor of another task's list is refused
		_, err = store.Comments(ctx, f.ws, f.c, f.member, page.NextCursor, 2)
		expectErr(t, err, ErrInvalidCursor)
		// a reply to a comment of another task is not found
		_, err = store.CreateComment(ctx, f.ws, f.c, f.owner, &ids[0], MarkdownContent("x", nil), "r", now)
		expectErr(t, err, ErrNotFound)

		_, err = store.UpdateComment(ctx, f.ws, f.a, ids[0], f.owner, MarkdownContent("edited", nil), 5, "r", now)
		var conflict *VersionConflictError
		if !errors.As(err, &conflict) {
			t.Fatalf("stale update: %v", err)
		}
		updated, err := store.UpdateComment(ctx, f.ws, f.a, ids[0], f.owner, MarkdownContent("edited", nil), 0, "r", now)
		if err != nil || updated.Version != 1 || updated.Body != "edited" {
			t.Fatalf("update = %+v, %v", updated, err)
		}
		if err := store.DeleteComment(ctx, f.ws, f.a, ids[0], f.owner, 0, "r", now); !errors.As(err, &conflict) {
			t.Fatalf("stale delete: %v", err)
		}
		if err := store.DeleteComment(ctx, f.ws, f.a, ids[0], f.owner, 1, "r", now); err != nil {
			t.Fatal(err)
		}
		if n := countRows(t, database, "SELECT COUNT(*) FROM task_comments WHERE id = $1", ids[0]); n != 0 {
			t.Fatalf("deleted comment rows = %d", n)
		}
		if n := countRows(t, database, "SELECT COUNT(*) FROM audit_events WHERE action IN ('comment.created', "+
			"'comment.updated', 'comment.deleted') AND workspace_id = $1", f.ws); n != 5 {
			t.Fatalf("audit rows = %d", n)
		}
	})
}

func TestOnlyTheAuthorEditsAndTheAuthorOrAManagerDeletes(t *testing.T) {
	testdb.EachBackend(t, func(t *testing.T, database *db.Database) {
		f := setup(t, database)
		ctx, store := context.Background(), NewStore(database)
		now := timestamp.Now()
		comment, err := store.CreateComment(ctx, f.ws, f.a, f.member, nil, MarkdownContent("mine", nil), "r", now)
		if err != nil {
			t.Fatal(err)
		}
		_, err = store.UpdateComment(ctx, f.ws, f.a, comment.ID, f.owner, MarkdownContent("theirs", nil), 0, "r", now)
		expectErr(t, err, ErrForbidden)
		ownersComment, err := store.CreateComment(ctx, f.ws, f.a, f.owner, nil, MarkdownContent("owner", nil), "r", now)
		if err != nil {
			t.Fatal(err)
		}
		expectErr(t, store.DeleteComment(ctx, f.ws, f.a, ownersComment.ID, f.member, 0, "r", now), ErrForbidden)
		if err := store.DeleteComment(ctx, f.ws, f.a, comment.ID, f.owner, 0, "r", now); err != nil {
			t.Fatal(err)
		}
	})
}

func TestCommentMentionsNotifyNewMembersOnce(t *testing.T) {
	testdb.EachBackend(t, func(t *testing.T, database *db.Database) {
		f := setup(t, database)
		ctx, store := context.Background(), NewStore(database)
		now := timestamp.Now()
		mentions := func() int64 {
			return countRows(t, database, "SELECT COUNT(*) FROM notifications WHERE recipient_user_id = $1 "+
				"AND kind = 'comment_mentioned'", f.member)
		}
		comment, err := store.CreateComment(ctx, f.ws, f.a, f.owner, nil, BlocksContent(mentionBlocks(t, f.member, f.owner)), "r", now)
		if err != nil {
			t.Fatal(err)
		}
		if comment.Body == "" || mentions() != 1 {
			t.Fatalf("body %q, mentions %d", comment.Body, mentions())
		}
		// the edit keeps the mention: nobody is notified again
		if _, err := store.UpdateComment(ctx, f.ws, f.a, comment.ID, f.owner, BlocksContent(mentionBlocks(t, f.member)), 0, "r", now); err != nil {
			t.Fatal(err)
		}
		if mentions() != 1 {
			t.Fatalf("mentions after edit = %d", mentions())
		}
		// markdown comments notify the ids the client names; a repeated id is invalid and writes nothing
		_, err = store.CreateComment(ctx, f.ws, f.a, f.owner, nil, MarkdownContent("x", []id.ID{f.member, f.member}), "r", now)
		expectInvalid(t, err, "mentioned_user_ids")
		if n := countRows(t, database, "SELECT COUNT(*) FROM task_comments WHERE body = 'x'"); n != 0 {
			t.Fatalf("rolled back comment rows = %d", n)
		}
		// blank blocks are no comment; an image alone is one
		blank, _ := doc.ParseBlocks([]byte(`[{"type":"paragraph","props":{},"content":[{"type":"text","text":"  ","styles":{}}],"children":[]}]`))
		_, err = store.CreateComment(ctx, f.ws, f.a, f.owner, nil, BlocksContent(blank), "r", now)
		expectInvalid(t, err, "body_json")
		image, _ := doc.ParseBlocks([]byte(`[{"type":"image","props":{"url":"https://example.com/a.png"},"children":[]}]`))
		if _, err := store.CreateComment(ctx, f.ws, f.a, f.owner, nil, BlocksContent(image), "r", now); err != nil {
			t.Fatal(err)
		}
	})
}

func TestNotificationReadStateIsPerRecipientAndFollowsProjectAccess(t *testing.T) {
	testdb.EachBackend(t, func(t *testing.T, database *db.Database) {
		f := setup(t, database)
		ctx, store := context.Background(), NewStore(database)
		now := timestamp.Now()
		for i := range 3 {
			if _, err := store.CreateComment(ctx, f.ws, f.a, f.owner, nil, BlocksContent(mentionBlocks(t, f.member)), "r", now+timestamp.Millis(i)); err != nil {
				t.Fatal(err)
			}
		}
		page, err := store.Notifications(ctx, f.ws, f.member, true, nil, 2)
		if err != nil || len(page.Items) != 2 || page.NextCursor == nil || page.Items[0].TaskStatusCategory == nil {
			t.Fatalf("unread page = %+v, %v", page, err)
		}
		newest := page.Items[0]
		// the owner cannot read the member's notification
		_, err = store.MarkNotificationRead(ctx, f.ws, f.owner, newest.ID, now)
		expectErr(t, err, ErrNotFound)
		read, err := store.MarkNotificationRead(ctx, f.ws, f.member, newest.ID, now)
		if err != nil || read.ReadAt == nil {
			t.Fatalf("read = %+v, %v", read, err)
		}
		again, err := store.MarkNotificationRead(ctx, f.ws, f.member, newest.ID, now+5)
		if err != nil || *again.ReadAt != *read.ReadAt {
			t.Fatalf("second read moved read_at: %+v, %v", again, err)
		}
		updated, err := store.MarkNotificationsRead(ctx, f.ws, f.member, now)
		if err != nil || updated != 2 {
			t.Fatalf("read-all = %d, %v", updated, err)
		}
		unread, err := store.Notifications(ctx, f.ws, f.member, true, nil, 50)
		if err != nil || len(unread.Items) != 0 {
			t.Fatalf("unread after read-all = %+v, %v", unread, err)
		}
		// a project the member no longer sees hides its task notifications
		exec(t, database, "UPDATE projects SET private = 1 WHERE id = $1", f.project)
		all, err := store.Notifications(ctx, f.ws, f.member, false, nil, 50)
		if err != nil || len(all.Items) != 0 {
			t.Fatalf("notifications of a hidden project = %+v, %v", all, err)
		}
	})
}

func enableTimeTracking(t *testing.T, database *db.Database, f fixture) {
	t.Helper()
	exec(t, database, "INSERT INTO project_task_fields (project_id, field_id, position) VALUES ($1, $2, 0)", f.project, f.timeField)
}

func TestMembersLogTheirOwnTimeAndAdminsManageEveryones(t *testing.T) {
	testdb.EachBackend(t, func(t *testing.T, database *db.Database) {
		f := setup(t, database)
		ctx, store := context.Background(), NewStore(database)
		now := timestamp.Now()
		day := "2026-11-10"
		_, err := store.CreateTimeEntry(ctx, f.ws, f.c, f.member, NewTimeEntry{Minutes: 30, WorkedOn: &day}, "r", now)
		var refused *RefusedError
		if !errors.As(err, &refused) || refused.Message != TimeTrackingOff {
			t.Fatalf("time tracking off: %v", err)
		}
		enableTimeTracking(t, database, f)
		_, err = store.CreateTimeEntry(ctx, f.ws, f.c, f.member, NewTimeEntry{Minutes: 30, UserID: &f.owner, WorkedOn: &day}, "r", now)
		expectErr(t, err, ErrForbidden)
		_, err = store.CreateTimeEntry(ctx, f.ws, f.c, f.member, NewTimeEntry{Minutes: 1441, WorkedOn: &day}, "r", now)
		expectInvalid(t, err, "minutes")
		mine, err := store.CreateTimeEntry(ctx, f.ws, f.c, f.member, NewTimeEntry{Minutes: 45, WorkedOn: &day, Note: "  work  "}, "r", now)
		if err != nil || mine.Note != "work" || !mine.CanEdit || mine.UserID != f.member {
			t.Fatalf("entry = %+v, %v", mine, err)
		}
		theirs, err := store.CreateTimeEntry(ctx, f.ws, f.c, f.owner, NewTimeEntry{Minutes: 15, UserID: &f.member, Billable: true}, "r", now)
		if err != nil || theirs.CreatedBy != f.owner || len(theirs.WorkedOn) != 10 {
			t.Fatalf("owner's entry for the member = %+v, %v", theirs, err)
		}
		// the parent sees its sub-issue's time
		parent, err := store.TimeEntries(ctx, f.ws, f.a, f.member)
		if err != nil || parent.TotalMinutes != 0 || parent.SubIssuesMinutes != 90 {
			t.Fatalf("parent totals = %+v, %v", parent, err)
		}
		list, err := store.TimeEntries(ctx, f.ws, f.c, f.member)
		if err != nil || len(list.Items) != 2 || list.TotalMinutes != 60 {
			t.Fatalf("entries = %+v, %v", list, err)
		}
		stale := uint64(7)
		minutes := uint32(50)
		_, err = store.UpdateTimeEntry(ctx, f.ws, mine.ID, f.member, TimeEntryChanges{Minutes: &minutes}, &stale, "r", now)
		var conflict *VersionConflictError
		if !errors.As(err, &conflict) {
			t.Fatalf("stale update: %v", err)
		}
		_, err = store.UpdateTimeEntry(ctx, f.ws, mine.ID, f.member, TimeEntryChanges{UserID: &f.owner}, nil, "r", now)
		expectErr(t, err, ErrForbidden)
		updated, err := store.UpdateTimeEntry(ctx, f.ws, mine.ID, f.member, TimeEntryChanges{Minutes: &minutes}, nil, "r", now)
		if err != nil || updated.Minutes != 50 || updated.Version != 1 {
			t.Fatalf("update = %+v, %v", updated, err)
		}
		// the owner's entries on b are not the member's to delete
		var ownerEntry id.ID
		if err := database.Pool().QueryRowContext(ctx, "SELECT id FROM task_time_entries WHERE task_id = $1 LIMIT 1", f.b).Scan(&ownerEntry); err != nil {
			t.Fatal(err)
		}
		expectErr(t, store.DeleteTimeEntry(ctx, f.ws, ownerEntry, f.member, "r", now), ErrForbidden)
		if err := store.DeleteTimeEntry(ctx, f.ws, mine.ID, f.member, "r", now); err != nil {
			t.Fatal(err)
		}
		var metadata string
		if err := database.Pool().QueryRowContext(ctx, "SELECT metadata_json FROM audit_events WHERE action = 'time_entry.updated' "+
			"AND resource_id = $1", mine.ID).Scan(&metadata); err != nil {
			t.Fatal(err)
		}
		want := `{"billable":false,"minutes":50,"previous":{"billable":false,"minutes":45,"user_id":"` + f.member.String() +
			`","worked_on":"2026-11-10"},"project_id":"` + f.project.String() + `","task_id":"` + f.c.String() +
			`","user_id":"` + f.member.String() + `","worked_on":"2026-11-10"}`
		if metadata != want {
			t.Fatalf("audit metadata\n got %s\nwant %s", metadata, want)
		}
	})
}

func TestCommentWithTimeIsOneWrite(t *testing.T) {
	testdb.EachBackend(t, func(t *testing.T, database *db.Database) {
		f := setup(t, database)
		ctx, store := context.Background(), NewStore(database)
		now := timestamp.Now()
		_, _, err := store.CreateCommentWithTime(ctx, f.ws, f.c, f.member, nil, MarkdownContent("spent", nil), 30, nil, "r", now)
		var refused *RefusedError
		if !errors.As(err, &refused) {
			t.Fatalf("time tracking off: %v", err)
		}
		if n := countRows(t, database, "SELECT COUNT(*) FROM task_comments WHERE task_id = $1", f.c); n != 0 {
			t.Fatalf("comment written without its time: %d", n)
		}
		enableTimeTracking(t, database, f)
		comment, entry, err := store.CreateCommentWithTime(ctx, f.ws, f.c, f.member, nil, MarkdownContent("spent", nil), 30, nil, "r", now)
		if err != nil || entry.CommentID == nil || *entry.CommentID != comment.ID || entry.Note != "spent" {
			t.Fatalf("comment %+v entry %+v, %v", comment, entry, err)
		}
	})
}

func TestWorkedOnIsACalendarDate(t *testing.T) {
	for input, want := range map[string]string{
		" 2026-11-10 ": "2026-11-10", "20261110": "2026-11-10", "+002026-11-10": "2026-11-10",
		"2026-11-10T10:00:00": "2026-11-10", "2026-11-10 10:00+05:00": "2026-11-10", "2024-02-29": "2024-02-29",
	} {
		if got, err := ParseWorkedOn(input); err != nil || got != want {
			t.Errorf("ParseWorkedOn(%q) = %q, %v", input, got, err)
		}
	}
	for _, bad := range []string{"2026-02-30", "10/11/2026", "2026-11-10T10:00:00Z", "", "20261-01-01",
		"2026-1110", "-000001-01-01", "2026-11-10T24:00", "2025-02-29"} {
		if _, err := ParseWorkedOn(bad); err == nil {
			t.Errorf("ParseWorkedOn(%q) accepted", bad)
		}
	}
	for minutes, ok := range map[uint32]bool{0: false, 1: true, 1440: true, 1441: false} {
		if _, err := checkMinutes(minutes); (err == nil) != ok {
			t.Errorf("checkMinutes(%d) = %v", minutes, err)
		}
	}
}
