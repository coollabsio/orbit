package integrations_test

// GitHub pull request notices in the Orbit inbox, and live refresh events.

import (
	"context"
	"strings"
	"testing"

	"github.com/coollabsio/orbit/server/internal/audit"
	"github.com/coollabsio/orbit/server/internal/platform/id"
	"github.com/coollabsio/orbit/server/internal/realtime"
)

// notified is the app, the owner connected as GitHub user 1 (octo) and a member as GitHub user 2 (mia).
func notified(t *testing.T, test func(t *testing.T, f *fixture, member id.ID)) {
	each(t, func(t *testing.T, f *fixture) {
		f.seedApp(true)
		f.connect(f.user, githubUser{1, "octo"}, "ghu_owner", nil, nil)
		member, _ := f.addMember("mia@example.com")
		f.connect(member, githubUser{2, "mia"}, "ghu_mia", nil, nil)
		test(t, f, member)
	})
}

// githubPull is a pull request as GitHub sends it in a delivery.
func githubPull(author githubUser) obj {
	return obj{
		"number": 12, "title": "Fix the login", "body": "", "state": "open", "merged": false, "draft": false,
		"html_url": "https://github.com/acme/repo/pull/12", "labels": []any{}, "updated_at": "2026-11-19T10:00:00Z",
		"user": obj{"id": author.id, "login": author.login},
	}
}

func delivery(action string, extra obj) obj {
	body := obj{"action": action, "repository": obj{"full_name": "acme/repo"}, "installation": obj{"id": 1234}}
	for name, value := range extra {
		body[name] = value
	}
	return body
}

type notice struct {
	recipient, kind, actorLogin string
	reviewState                 *string
	dedupeKey                   string
}

func (f *fixture) notices() []notice {
	f.t.Helper()
	rows, err := f.db.Pool().QueryContext(context.Background(), "SELECT recipient_user_id, kind, github_actor_login, "+
		"github_review_state, dedupe_key FROM notifications WHERE kind LIKE 'github_%' ORDER BY created_at, id")
	if err != nil {
		f.t.Fatal(err)
	}
	defer rows.Close()
	var out []notice
	for rows.Next() {
		var n notice
		if err := rows.Scan(&n.recipient, &n.kind, &n.actorLogin, &n.reviewState, &n.dedupeKey); err != nil {
			f.t.Fatal(err)
		}
		out = append(out, n)
	}
	return out
}

func (f *fixture) deliver(event, deliveryID string, body any) {
	f.t.Helper()
	if r := f.webhook(event, deliveryID, body); r.status < 200 || r.status > 299 {
		f.t.Fatalf("%s %s: %d %s", event, deliveryID, r.status, r.raw)
	}
}

func reviewRequest(reviewer obj) obj {
	return delivery("review_requested", obj{"pull_request": githubPull(githubUser{1, "octo"}),
		"requested_reviewer": reviewer, "sender": obj{"id": 1, "login": "octo"}})
}

// The notification table refuses GitHub columns on other kinds and a review notice without its state.
func TestGithubNoticeColumnsAreChecked(t *testing.T) {
	notified(t, func(t *testing.T, f *fixture, member id.ID) {
		insert := func(kind string, state any) error {
			_, err := f.db.Pool().Exec("INSERT INTO notifications (id, workspace_id, recipient_user_id, actor_user_id, kind, "+
				"dedupe_key, created_at, github_repository, github_pull_number, github_actor_login, github_review_state) "+
				"VALUES ($1, $2, $3, $3, $4, $5, 1, 'acme/repo', 12, 'octo', $6)", id.New().String(), f.ws(),
				member.String(), kind, id.New().String(), state)
			return err
		}
		if insert("github_review", "approved") != nil || insert("github_merged", nil) != nil {
			t.Fatal("valid notices refused")
		}
		if insert("github_review", nil) == nil || insert("task_assigned", nil) == nil {
			t.Fatal("invalid notices accepted")
		}
	})
}

// A review request notifies the connected reviewer, with the requester's Orbit user as actor.
func TestReviewRequestNotifiesConnectedReviewer(t *testing.T) {
	notified(t, func(t *testing.T, f *fixture, member id.ID) {
		f.deliver("pull_request", "d-1", reviewRequest(obj{"id": 2, "login": "mia"}))
		rows := f.notices()
		if len(rows) != 1 || rows[0].recipient != member.String() || rows[0].kind != "github_review_requested" ||
			rows[0].actorLogin != "octo" {
			t.Fatalf("notices: %+v", rows)
		}
		var actor string
		f.scalar(&actor, "SELECT actor_user_id FROM notifications WHERE kind = 'github_review_requested'")
		if actor != f.user.String() {
			t.Fatalf("actor %s", actor)
		}
	})
}

// The delivery id is not signed: the same body with another id is the same request. A new request (a changed
// updated_at) is a new notice.
func TestReplayedReviewRequestWithANewDeliveryIDMakesNoSecondNotice(t *testing.T) {
	notified(t, func(t *testing.T, f *fixture, member id.ID) {
		body := reviewRequest(obj{"id": 2, "login": "mia"})
		f.deliver("pull_request", "d-1", body)
		f.deliver("pull_request", "d-2", body)
		if n := len(f.notices()); n != 1 {
			t.Fatalf("%d notices", n)
		}
		body["pull_request"].(obj)["updated_at"] = "2026-11-19T11:00:00Z"
		f.deliver("pull_request", "d-3", body)
		if n := len(f.notices()); n != 2 {
			t.Fatalf("%d notices", n)
		}
	})
}

// No notice for: an unconnected reviewer, a team, a self review, a close without merge, a recipient who cannot see
// the project.
func TestDeliveriesThatMakeNoNotice(t *testing.T) {
	notified(t, func(t *testing.T, f *fixture, member id.ID) {
		f.deliver("pull_request", "d-1", reviewRequest(obj{"id": 99, "login": "stranger"}))
		f.deliver("pull_request", "d-2", delivery("review_requested", obj{"pull_request": githubPull(githubUser{1, "octo"}),
			"requested_team": obj{"id": 5, "slug": "core"}, "sender": obj{"id": 1, "login": "octo"}}))
		f.deliver("pull_request_review", "d-3", delivery("submitted", obj{"pull_request": githubPull(githubUser{2, "mia"}),
			"review": review(501, "commented", githubUser{2, "mia"}), "sender": obj{"id": 2, "login": "mia"}}))
		f.deliver("pull_request", "d-4", delivery("closed", obj{"pull_request": githubPull(githubUser{2, "mia"}),
			"sender": obj{"id": 1, "login": "octo"}}))
		if rows := f.notices(); len(rows) != 0 {
			t.Fatalf("notices: %+v", rows)
		}
		f.exec("UPDATE projects SET private = 1 WHERE id = $1", f.project.String())
		f.deliver("pull_request", "d-5", reviewRequest(obj{"id": 2, "login": "mia"}))
		if rows := f.notices(); len(rows) != 0 {
			t.Fatalf("private: %+v", rows)
		}
	})
}

func review(reviewID int, state string, reviewer githubUser) obj {
	return obj{"id": reviewID, "state": state, "body": "", "user": obj{"id": reviewer.id, "login": reviewer.login}}
}

// A review and its comments are one notice to the author, and a repeated delivery adds none.
func TestReviewAndItsCommentsMakeOneNotice(t *testing.T) {
	notified(t, func(t *testing.T, f *fixture, member id.ID) {
		submitted := delivery("submitted", obj{"pull_request": githubPull(githubUser{2, "mia"}),
			"review": review(500, "approved", githubUser{1, "octo"}), "sender": obj{"id": 1, "login": "octo"}})
		f.deliver("pull_request_review", "d-1", submitted)
		f.deliver("pull_request_review", "d-1", submitted)
		for index, deliveryID := range []string{"d-2", "d-3"} {
			f.deliver("pull_request_review_comment", deliveryID, delivery("created", obj{
				"pull_request": githubPull(githubUser{2, "mia"}),
				"comment":      obj{"id": 900 + index, "pull_request_review_id": 500, "user": obj{"id": 1, "login": "octo"}},
				"sender":       obj{"id": 1, "login": "octo"}}))
		}
		rows := f.notices()
		if len(rows) != 1 || rows[0].recipient != member.String() || rows[0].kind != "github_review" ||
			rows[0].reviewState == nil || *rows[0].reviewState != "approved" {
			t.Fatalf("notices: %+v", rows)
		}
	})
}

// A merge notifies the author, with a dedupe key unique to the workspace.
func TestMergedNotifiesAuthor(t *testing.T) {
	notified(t, func(t *testing.T, f *fixture, member id.ID) {
		merged := githubPull(githubUser{2, "mia"})
		merged["merged"], merged["state"], merged["merged_by"] = true, "closed", obj{"id": 1, "login": "octo"}
		f.deliver("pull_request", "d-1", delivery("closed", obj{"pull_request": merged, "sender": obj{"id": 1, "login": "octo"}}))
		rows := f.notices()
		if len(rows) != 1 || rows[0].recipient != member.String() || rows[0].kind != "github_merged" ||
			!strings.HasPrefix(rows[0].dedupeKey, f.ws()+":") {
			t.Fatalf("notices: %+v", rows)
		}
	})
}

// A push and a check suite tell open viewers which pull requests changed; a check run makes no event, and the
// live refresh rows stay out of the audit log.
func TestLiveRefreshEvents(t *testing.T) {
	notified(t, func(t *testing.T, f *fixture, member id.ID) {
		zero := int64(0)
		f.deliver("check_run", "d-0", delivery("completed", obj{"check_run": obj{"pull_requests": []any{obj{"number": 12}}}}))
		events, err := realtime.Replay(context.Background(), f.db, f.workspace, &zero)
		if err != nil || len(events.GithubPulls) != 0 {
			t.Fatalf("check run: %v %v", events, err)
		}
		f.deliver("pull_request", "d-1", delivery("synchronize", obj{"pull_request": githubPull(githubUser{2, "mia"}),
			"sender": obj{"id": 2, "login": "mia"}}))
		f.deliver("check_suite", "d-2", delivery("completed", obj{"check_suite": obj{"pull_requests": []any{
			obj{"number": 12}, obj{"number": 13}}}}))
		events, err = realtime.Replay(context.Background(), f.db, f.workspace, &zero)
		if err != nil || !jsonEqual(events.GithubPulls, []string{"acme/repo#12", "acme/repo#13"}) {
			t.Fatalf("events: %+v %v", events, err)
		}
		listed, _, err := audit.List(context.Background(), f.db.Pool(), f.workspace, nil, 100)
		if err != nil {
			t.Fatal(err)
		}
		global, _, err := audit.ListGlobal(context.Background(), f.db.Pool(), &f.workspace, nil, nil, 100)
		if err != nil {
			t.Fatal(err)
		}
		for _, event := range append(listed, global...) {
			if event.ResourceType == "github_pull" {
				t.Fatalf("audit log shows %+v", event)
			}
		}
	})
}

// A member who cannot see the project is not told its pull requests; a repository no project links is never named.
func TestAMemberWhoCannotSeeTheProjectIsNotToldItsPullRequests(t *testing.T) {
	notified(t, func(t *testing.T, f *fixture, member id.ID) {
		sessionOf := func(user id.ID) id.ID {
			var raw string
			f.scalar(&raw, "SELECT id FROM sessions WHERE user_id = $1 ORDER BY created_at DESC LIMIT 1", user.String())
			parsed, err := id.Parse(raw)
			if err != nil {
				t.Fatal(err)
			}
			return parsed
		}
		visible := func(user id.ID) []string {
			pulls, err := realtime.VisiblePulls(context.Background(), f.db, f.workspace, sessionOf(user),
				[]string{"acme/repo#12", "other/repo#1"})
			if err != nil {
				t.Fatal(err)
			}
			return pulls
		}
		if got := visible(member); !jsonEqual(got, []string{"acme/repo#12"}) {
			t.Fatalf("member: %v", got)
		}
		f.exec("UPDATE projects SET private = 1 WHERE id = $1", f.project.String())
		if got := visible(member); len(got) != 0 {
			t.Fatalf("private: %v", got)
		}
		if got := visible(f.user); !jsonEqual(got, []string{"acme/repo#12"}) {
			t.Fatalf("owner: %v", got)
		}
	})
}
