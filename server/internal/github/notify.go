package github

// GitHub pull request events → Orbit inbox notices (pushed by the inbox service). A GitHub account maps
// to the Orbit member who connected it in this workspace; members without a connection get nothing, because Orbit
// cannot know who they are. No pull request content is stored: only the repository, the number and who acted.

import (
	"context"
	"database/sql"
	"errors"
	"strconv"
	"strings"

	"github.com/coollabsio/orbit/server/internal/access"
	"github.com/coollabsio/orbit/server/internal/audit"
	"github.com/coollabsio/orbit/server/internal/platform/db"
	"github.com/coollabsio/orbit/server/internal/platform/id"
	"github.com/coollabsio/orbit/server/internal/platform/timestamp"
)

// notice is one notice to write.
type notice struct {
	recipientGithubID int64
	actorGithubID     *int64
	actorLogin        string
	kind              string
	reviewState       *string
	dedupeKey         string
}

// login is `value["login"].as_str().unwrap_or("someone")`.
func login(value any) string { return strOr(at(value, "login"), "someone") }

// noticeOf is what a webhook delivery means for the inbox; nil when it is no notice.
func noticeOf(event string, payload any) *notice {
	action := strOr(at(payload, "action"), "")
	fullName, ok := asStr(at(payload, "repository", "full_name"))
	if !ok {
		return nil
	}
	repository := strings.ToLower(fullName)
	pull := at(payload, "pull_request")
	number, ok := asI64(at(pull, "number"))
	if !ok {
		return nil
	}
	author, ok := asI64(at(pull, "user", "id"))
	if !ok {
		return nil
	}
	switch {
	// a review asked of a person (team requests carry `requested_team` instead and are left out)
	case event == "pull_request" && action == "review_requested":
		reviewer, ok := asI64(at(payload, "requested_reviewer", "id"))
		if !ok {
			return nil
		}
		// A new request changes `updated_at`; a resent copy of the same signed body does not. (The delivery id is
		// not signed: a replay with a new one must not make a new notice.)
		updated := text(at(pull, "updated_at"))
		return &notice{
			recipientGithubID: reviewer,
			actorGithubID:     optI64(at(payload, "sender", "id")),
			actorLogin:        login(at(payload, "sender")),
			kind:              "github_review_requested",
			dedupeKey: "github:rr:" + repository + "#" + strconv.FormatInt(number, 10) + ":" +
				strconv.FormatInt(reviewer, 10) + ":" + updated,
		}
	// A review on the author's pull request. GitHub sends one for a review with many inline comments, and one for a
	// single comment or a reply too (each is a one-comment review): one notice for each review id.
	case event == "pull_request_review" && action == "submitted":
		review := at(payload, "review")
		stateText, ok := asStr(at(review, "state"))
		if !ok {
			return nil
		}
		var state string
		switch asciiLower(stateText) {
		case "approved", "changes_requested", "commented":
			state = asciiLower(stateText)
		default:
			return nil
		}
		reviewID, ok := asI64(at(review, "id"))
		if !ok {
			return nil
		}
		return &notice{
			recipientGithubID: author,
			actorGithubID:     optI64(at(review, "user", "id")),
			actorLogin:        login(at(review, "user")),
			kind:              "github_review",
			reviewState:       &state,
			dedupeKey:         "github:review:" + strconv.FormatInt(reviewID, 10) + ":" + strconv.FormatInt(author, 10),
		}
	case event == "pull_request" && action == "closed" && isTrue(at(pull, "merged")):
		by := at(payload, "sender")
		if _, ok := at(pull, "merged_by").(map[string]any); ok {
			by = at(pull, "merged_by")
		}
		return &notice{
			recipientGithubID: author,
			actorGithubID:     optI64(at(by, "id")),
			actorLogin:        login(by),
			kind:              "github_merged",
			dedupeKey:         "github:merged:" + repository + "#" + strconv.FormatInt(number, 10) + ":" + strconv.FormatInt(author, 10),
		}
	}
	return nil
}

// asciiLower is to_ascii_lowercase.
func asciiLower(value string) string {
	b := []byte(value)
	for i, c := range b {
		if 'A' <= c && c <= 'Z' {
			b[i] = c + 32
		}
	}
	return string(b)
}

// NotifyPullEvent is notify_pull_event: it writes the inbox notice for a pull request event, if it is one. Unknown
// recipients, members who cannot see a project connected to the repository, and people acting on their own pull
// request get nothing. A delivery GitHub retries makes no second notice (dedupe_key).
func NotifyPullEvent(ctx context.Context, database *db.Database, workspace id.ID, event string, payload any) error {
	n := noticeOf(event, payload)
	if n == nil {
		return nil
	}
	if n.actorGithubID != nil && *n.actorGithubID == n.recipientGithubID {
		return nil
	}
	repository := strings.ToLower(text(at(payload, "repository", "full_name")))
	number := integer(at(payload, "pull_request", "number"))
	pool := database.Pool()
	member := func(githubID int64) (*string, error) {
		var user string
		err := pool.QueryRowContext(ctx, "SELECT user_id FROM github_user_connections WHERE workspace_id = $1 "+
			"AND github_user_id = $2", workspace.String(), githubID).Scan(&user)
		if errors.Is(err, sql.ErrNoRows) {
			return nil, nil
		}
		if err != nil {
			return nil, err
		}
		return &user, nil
	}
	recipient, err := member(n.recipientGithubID)
	if err != nil || recipient == nil {
		return err
	}
	var actor *string
	if n.actorGithubID != nil {
		if actor, err = member(*n.actorGithubID); err != nil {
			return err
		}
	}
	var sees int64
	if err := pool.QueryRowContext(ctx, "SELECT COUNT(*) FROM github_project_connections c JOIN projects p ON p.id = c.project_id "+
		"WHERE c.workspace_id = $1 AND lower(c.repository) = $2 AND p.deleted_at IS NULL AND "+
		access.UserSeesProjectSQL("p.id", "$3"), workspace.String(), repository, *recipient).Scan(&sees); err != nil {
		return err
	}
	if sees == 0 {
		return nil
	}
	// the actor column needs an Orbit user: the recipient stands in for a GitHub account without one
	actorUser := *recipient
	if actor != nil {
		actorUser = *actor
	}
	tx, err := database.ImmediateTransaction(ctx)
	if err != nil {
		return err
	}
	defer tx.Rollback()
	if _, err := tx.ExecContext(ctx, "INSERT INTO notifications (id, workspace_id, recipient_user_id, actor_user_id, kind, "+
		"dedupe_key, created_at, github_repository, github_pull_number, github_actor_login, github_review_state) "+
		"SELECT $1, $2, $3, $4, $5, $6, $7, $8, $9, $10, $11 "+
		"WHERE EXISTS (SELECT 1 FROM memberships WHERE workspace_id = $12 AND user_id = $13) "+
		"ON CONFLICT (dedupe_key) DO NOTHING",
		id.New().String(), workspace.String(), *recipient, actorUser, n.kind,
		// dedupe_key is unique across workspaces; two workspaces can connect the same repository
		workspace.String()+":"+n.dedupeKey,
		timestamp.Now().Int64(), repository, number, n.actorLogin, n.reviewState, workspace.String(), *recipient); err != nil {
		return err
	}
	return tx.Commit()
}

// ChangedPulls is changed_pulls: the pull requests a webhook delivery changes for an open viewer, `owner/repo#n`,
// lower-case. Check runs are left out: their check suite reports the same change once, not once for each CI job.
func ChangedPulls(event string, payload any) []string {
	fullName, ok := asStr(at(payload, "repository", "full_name"))
	if !ok {
		return nil
	}
	repository := strings.ToLower(fullName)
	action := strOr(at(payload, "action"), "")
	var numbers []int64
	switch {
	case event == "pull_request" && (action == "synchronize" || action == "edited" || action == "closed" ||
		action == "reopened" || action == "ready_for_review" || action == "converted_to_draft"),
		event == "pull_request_review", event == "pull_request_review_comment", event == "pull_request_review_thread":
		if number, ok := asI64(at(payload, "pull_request", "number")); ok {
			numbers = append(numbers, number)
		}
	case event == "check_suite" && action == "completed":
		for _, pull := range list(at(payload, "check_suite", "pull_requests")) {
			if number, ok := asI64(at(pull, "number")); ok {
				numbers = append(numbers, number)
			}
		}
	}
	var pulls []string
	for i, number := range numbers {
		if i == 20 {
			break
		}
		pulls = append(pulls, repository+"#"+strconv.FormatInt(number, 10))
	}
	return pulls
}

// RecordPullChanges is record_pull_changes: it tells the workspace's open viewers which pull requests changed, one
// github_pull audit row each, which the realtime stream reports in `github_pulls`. Only for repositories connected
// to a project of the workspace.
func RecordPullChanges(ctx context.Context, database *db.Database, workspace id.ID, pulls []string, requestID string) error {
	if len(pulls) == 0 {
		return nil
	}
	repository, _, _ := strings.Cut(pulls[0], "#")
	var connected int64
	if err := database.Pool().QueryRowContext(ctx, "SELECT COUNT(*) FROM github_project_connections WHERE workspace_id = $1 "+
		"AND lower(repository) = $2", workspace.String(), repository).Scan(&connected); err != nil {
		return err
	}
	if connected == 0 {
		return nil
	}
	tx, err := database.ImmediateTransaction(ctx)
	if err != nil {
		return err
	}
	defer tx.Rollback()
	for _, pull := range pulls {
		if err := audit.Record(ctx, tx, workspace, audit.Entry{
			Action:       "github.pull.changed",
			Outcome:      audit.Success,
			ResourceType: "github_pull",
			RequestID:    requestID,
			Metadata:     map[string]any{"pull": pull},
			Now:          timestamp.Now(),
		}); err != nil {
			return err
		}
	}
	return tx.Commit()
}

// IsNoticeEvent is is_notice_event: the events that can make a notice (the webhook calls NotifyPullEvent for them).
func IsNoticeEvent(event string) bool {
	return event == "pull_request" || event == "pull_request_review"
}
