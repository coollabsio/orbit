package chat_test

// c2_safety_test.go: reports of chat messages and blocks between users.

import (
	"net/http"
	"strings"
	"testing"
	"time"

	"github.com/coollabsio/orbit/server/internal/chat"
	"github.com/coollabsio/orbit/server/internal/mailer"
	"github.com/coollabsio/orbit/server/internal/platform/db"
)

func (u user) c2Report(message string, body any) (int, map[string]any) {
	u.w.t.Helper()
	status, decoded := u.call("POST", "/chat/messages/"+message+"/report", body)
	object, _ := decoded.(map[string]any)
	return status, object
}

func c2ReportNotifications(t *testing.T, database *db.Database, recipient user) []string {
	t.Helper()
	return c2Strings(t, database, "SELECT chat_report_id FROM notifications WHERE recipient_user_id = $1 "+
		"AND kind = 'chat_reported' ORDER BY id", recipient.id)
}

func TestC2AMemberReportsAMessageTheyCanReadAndOwnersAndAdminsActOnIt(t *testing.T) {
	c2Each(t, func(t *testing.T, database *db.Database) {
		var outbox *mailer.Outbox
		w, owner := c2World(t, database, func(s *chat.Services) {
			s.Mailer, outbox = mailer.Recording(database, "https://orbit.example")
		})
		// The owner set the installation up, so it is its admin (complete_setup), who gets the report emails.
		c2Exec(t, database, "UPDATE users SET installation_admin = 1 WHERE id = $1", owner.id)
		ada := w.c2Join("ada", "member")
		bob := w.c2Join("bob", "member")
		outsider := w.c2Outsider("outsider")
		general := a1General(owner)
		message := owner.send(general, "Buy cheap watches")["id"].(string)

		status, report := ada.c2Report(message, map[string]any{"reason": "spam", "note": "  Again  "})
		a1Eq(t, "report status", status, http.StatusOK)
		a1Eq(t, "reason", report["reason"], "spam")
		a1Eq(t, "note", report["note"], "Again")
		a1Eq(t, "body", report["body"], "Buy cheap watches")
		a1Eq(t, "reporter", report["reporter_id"], ada.id.String())
		a1Eq(t, "author", report["author_id"], owner.id.String())
		reportID := report["id"].(string)
		a1Eq(t, "notifications", c2ReportNotifications(t, database, owner), []string{reportID})
		// The email is sent in the background, after the answer.
		emails := outbox.Messages()
		for deadline := time.Now().Add(2 * time.Second); len(emails) == 0 && time.Now().Before(deadline); {
			time.Sleep(10 * time.Millisecond)
			emails = outbox.Messages()
		}
		a1Eq(t, "emails", len(emails), 1)
		a1Eq(t, "email to", emails[0].To, "owner@example.com")
		if !strings.Contains(emails[0].Body, "Reason: spam") || !strings.Contains(emails[0].Body, `"Buy cheap watches"`) {
			t.Fatalf("email body %q", emails[0].Body)
		}

		// A second report of the same message is the first one, with no new notice.
		status, again := ada.c2Report(message, map[string]any{"reason": "other"})
		a1Eq(t, "second report", status, http.StatusOK)
		a1Eq(t, "second report id", again["id"], reportID)
		a1Eq(t, "notifications after again", len(c2ReportNotifications(t, database, owner)), 1)
		time.Sleep(100 * time.Millisecond)
		a1Eq(t, "emails after again", len(outbox.Messages()), 1)

		// Nobody reports their own message, and the reason and note are checked.
		status, _ = owner.c2Report(message, map[string]any{"reason": "spam"})
		a1Eq(t, "own message", status, http.StatusForbidden)
		status, _ = bob.c2Report(message, map[string]any{"reason": "rude"})
		a1Eq(t, "unknown reason", status, http.StatusBadRequest)
		status, _ = bob.c2Report(message, map[string]any{"reason": "other", "note": strings.Repeat("x", 501)})
		a1Eq(t, "long note", status, http.StatusUnprocessableEntity)

		// A message the caller cannot read does not exist for them: a DM of others, or any message for someone
		// outside the workspace.
		dm := ada.dm(bob)
		private := bob.send(dm, "You are an idiot")["id"].(string)
		for _, c := range []struct {
			who    user
			target string
		}{{owner, private}, {outsider, message}} {
			status, problem := c.who.c2Report(c.target, map[string]any{"reason": "spam"})
			if status != http.StatusNotFound {
				t.Fatalf("report of %s by %s: status %d: %v", c.target, c.who.id, status, problem)
			}
		}

		// Ada reports Bob in their DM. The owner cannot read the DM, but reads the report and deletes the
		// message; a member can do neither.
		status, report = ada.c2Report(private, map[string]any{"reason": "harassment"})
		a1Eq(t, "dm report", status, http.StatusOK)
		dmReport := report["id"].(string)
		status, _ = ada.call("GET", "/chat/reports", nil)
		a1Eq(t, "member lists reports", status, http.StatusForbidden)
		status, _ = bob.call("DELETE", "/chat/reports/"+dmReport+"/message", nil)
		a1Eq(t, "member deletes reported", status, http.StatusForbidden)
		var listed []string
		for _, r := range owner.list("GET", "/chat/reports") {
			listed = append(listed, r["body"].(string)+"|"+r["reporter_name"].(string)+"|"+
				map[bool]string{true: "deleted", false: "kept"}[r["message_deleted"].(bool)])
		}
		a1Eq(t, "reports", listed, []string{"You are an idiot|ada|kept", "Buy cheap watches|ada|kept"})
		status, _ = owner.call("DELETE", "/chat/reports/"+dmReport+"/message", nil)
		a1Eq(t, "owner deletes reported", status, http.StatusOK)
		page := ada.must(http.StatusOK, "GET", "/chat/conversations/"+dm+"/messages", nil)
		if items, _ := page["items"].([]any); len(items) != 0 {
			t.Fatalf("the DM still has %v", items)
		}
		first := owner.list("GET", "/chat/reports")[0]
		a1Eq(t, "message_deleted", first["message_deleted"], true)
		a1Eq(t, "kept body", first["body"], "You are an idiot")
	})
}

func TestC2ABlockedPersonCannotOpenOrWriteADmWithTheBlocker(t *testing.T) {
	c2Each(t, func(t *testing.T, database *db.Database) {
		w, owner := c2World(t, database, nil)
		ada := w.c2Join("ada", "member")
		bob := w.c2Join("bob", "member")
		outsider := w.c2Outsider("outsider")
		dm := bob.dm(ada)

		block := func(target user) string { return "/api/v1/chat/blocks/" + target.id.String() }
		for range 2 {
			status, _ := ada.raw("PUT", block(bob), nil)
			a1Eq(t, "block", status, http.StatusNoContent)
		}
		status, listed := ada.raw("GET", "/api/v1/chat/blocks", nil)
		a1Eq(t, "blocks status", status, http.StatusOK)
		blocks := objects(listed)
		a1Eq(t, "blocks", len(blocks), 1)
		a1Eq(t, "blocked id", blocks[0]["user_id"], bob.id.String())
		a1Eq(t, "blocked name", blocks[0]["display_name"], "bob")
		_, theirs := bob.raw("GET", "/api/v1/chat/blocks", nil)
		a1Eq(t, "bob's blocks", theirs, []any{})

		// Only people who share a workspace, and not oneself.
		status, _ = ada.raw("PUT", block(outsider), nil)
		a1Eq(t, "block outsider", status, http.StatusNotFound)
		status, _ = ada.raw("PUT", block(ada), nil)
		a1Eq(t, "block self", status, http.StatusUnprocessableEntity)

		bob.c2Expect(http.StatusForbidden, "chat_forbidden", "POST", "/chat/dms",
			map[string]any{"user_ids": []string{ada.id.String()}})
		bob.c2Expect(http.StatusForbidden, "", "POST", "/chat/conversations/"+dm+"/messages",
			map[string]any{"body": "Hello?", "nonce": "b1"})
		bob.c2Expect(http.StatusForbidden, "", "POST", "/chat/dms",
			map[string]any{"user_ids": []string{ada.id.String(), owner.id.String()}})
		// The blocker still writes, and Bob still writes in channels.
		ada.send(dm, "Stop")
		bob.send(a1General(owner), "Hi all")

		status, _ = ada.raw("DELETE", block(bob), nil)
		a1Eq(t, "unblock", status, http.StatusNoContent)
		bob.send(dm, "Sorry")
		bob.dm(ada)
	})
}
