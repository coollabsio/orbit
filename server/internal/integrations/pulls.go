package integrations

// Pull requests in Orbit, read with the member's own GitHub token. Orbit's own rule comes
// first (the member sees a project connected to the repository); then GitHub's (the member's token can read it).

import (
	"context"
	"database/sql"
	"errors"
	"net/http"
	"strconv"
	"strings"

	"github.com/coollabsio/orbit/server/internal/access"
	"github.com/coollabsio/orbit/server/internal/github"
	"github.com/coollabsio/orbit/server/internal/httpx"
	"github.com/coollabsio/orbit/server/internal/platform/id"
)

// pullAccess is who reads which pull request, with which token.
type pullAccess struct {
	workspace id.ID
	user      id.ID
	token     *github.UserToken
	pull      github.PullRef
}

func notFound() *httpx.Error { return (&github.Error{Kind: github.NotFound}).API() }

// pullNumber is the {number} path segment as the routes read it: a value that is
// not an int64 is a plain-text 400.
func pullNumber(c *httpx.Ctx) (int64, bool) {
	value := c.Path("number")
	number, err := strconv.ParseInt(value, 10, 64)
	if err != nil {
		httpx.PlainText(c.W, http.StatusBadRequest,
			"Invalid URL: Cannot parse value at index 3 with value `"+value+"` to a `i64`")
		return 0, false
	}
	return number, true
}

// access is pull_access: the member, the pull request and their token; 404 when Orbit or the names say no.
func (h *routes) access(c *httpx.Ctx, number int64) (*pullAccess, error) {
	owner, repo := c.Path("owner"), c.Path("repo")
	if !github.ValidName(owner) || !github.ValidName(repo) || number <= 0 {
		return nil, notFound()
	}
	workspace := c.Path("workspace_id")
	workspaceID, user, _, err := h.workspaceAccess(c, workspace)
	if err != nil {
		return nil, err
	}
	pull := github.PullRef{Owner: owner, Repo: repo, Number: number}
	var connected int64
	if err := h.db.Pool().QueryRowContext(c.Context(), "SELECT COUNT(*) FROM github_project_connections c "+
		"JOIN projects p ON p.id = c.project_id WHERE c.workspace_id = $1 AND lower(c.repository) = $2 "+
		"AND p.deleted_at IS NULL AND "+access.UserSeesProjectSQL("p.id", "$3"), workspace, pull.Repository(),
		user.String()).Scan(&connected); err != nil {
		return nil, internal(err)
	}
	if connected == 0 {
		return nil, notFound()
	}
	token, err := h.Github.UserToken(c.Context(), workspaceID, user)
	if err != nil {
		return nil, github.TokenAPI(err)
	}
	return &pullAccess{workspace: workspaceID, user: user, token: token, pull: pull}, nil
}

// failed is github_failed: a GitHub error as the API answers it; a 401 also marks the member's connection broken.
func (h *routes) failed(ctx context.Context, a *pullAccess, err error) error {
	if github.IsKind(err, github.Unauthorized) {
		_ = h.Github.MarkBroken(ctx, a.workspace, a.user, a.token.Token)
	}
	return github.APIError(err)
}

// pullRoute runs a read of one pull request: the path, then access, then run.
func (h *routes) pullRoute(c *httpx.Ctx, run func(a *pullAccess) (any, error)) error {
	number, ok := pullNumber(c)
	if !ok {
		return nil
	}
	a, err := h.access(c, number)
	if err != nil {
		return err
	}
	result, err := run(a)
	if err != nil {
		return h.failed(c.Context(), a, err)
	}
	return c.OK(result)
}

func (h *routes) getGithubPull(c *httpx.Ctx) error {
	number, ok := pullNumber(c)
	if !ok {
		return nil
	}
	a, err := h.access(c, number)
	if err != nil {
		return err
	}
	detail, err := github.Detail(c.Context(), h.Github.Client, a.token.Token, a.pull)
	if err != nil {
		return h.failed(c.Context(), a, err)
	}
	if detail.Tasks, err = h.linkedTasks(c, a); err != nil {
		return err
	}
	return c.OK(detail)
}

// linkedTasks are the Orbit tasks linked to the pull request (the webhook's label sync) that the member sees.
func (h *routes) linkedTasks(c *httpx.Ctx, a *pullAccess) ([]github.PullTaskRef, error) {
	rows, err := h.db.Pool().QueryContext(c.Context(), "SELECT t.id, t.title FROM tasks t WHERE t.deleted_at IS NULL "+
		"AND t.workspace_id = $1 AND "+access.UserSeesProjectSQL("t.project_id", "$4")+" AND t.id IN ("+
		"SELECT task_id FROM github_issue_links WHERE workspace_id = $1 AND lower(repository) = $2 AND issue_number = $3 "+
		"AND kind = 'pull_request') ORDER BY t.title", a.workspace.String(), a.pull.Repository(), a.pull.Number,
		a.user.String())
	if err != nil {
		return nil, internal(err)
	}
	defer rows.Close()
	tasks := []github.PullTaskRef{}
	for rows.Next() {
		var task github.PullTaskRef
		if err := rows.Scan(&task.TaskID, &task.Title); err != nil {
			return nil, internal(err)
		}
		tasks = append(tasks, task)
	}
	if err := rows.Err(); err != nil {
		return nil, internal(err)
	}
	return tasks, nil
}

func (h *routes) listGithubPullFiles(c *httpx.Ctx) error {
	return h.pullRoute(c, func(a *pullAccess) (any, error) {
		return github.Files(c.Context(), h.Github.Client, a.token.Token, a.pull)
	})
}

func (h *routes) getGithubPullContents(c *httpx.Ctx) error {
	number, ok := pullNumber(c)
	if !ok {
		return nil
	}
	query, rejection := parseContentsQuery(c.R.URL.RawQuery)
	if rejection != "" {
		httpx.PlainText(c.W, http.StatusBadRequest, rejection)
		return nil
	}
	if !github.ValidFilePath(query.path) || query.sha == "" || len(query.sha) > 64 || !github.AllAlnum(query.sha) {
		return notFound()
	}
	a, err := h.access(c, number)
	if err != nil {
		return err
	}
	contents, err := github.Contents(c.Context(), h.Github.Client, a.token.Token, a.pull, query.path, query.sha)
	if err != nil {
		return h.failed(c.Context(), a, err)
	}
	return c.OK(contents)
}

func (h *routes) listGithubPullThreads(c *httpx.Ctx) error {
	return h.pullRoute(c, func(a *pullAccess) (any, error) {
		// two independent GitHub queries: asked at the same time
		type pendingResult struct {
			review *github.PendingReview
			err    error
		}
		pending := make(chan pendingResult, 1)
		go func() {
			review, err := github.GetPendingReview(c.Context(), h.Github.Client, a.token.Token, a.pull)
			pending <- pendingResult{review, err}
		}()
		threads, err := github.Threads(c.Context(), h.Github.Client, a.token.Token, a.pull)
		review := <-pending
		if err != nil {
			return nil, err
		}
		if review.err != nil {
			return nil, review.err
		}
		return github.PullThreads{Threads: threads, PendingReview: review.review}, nil
	})
}

func (h *routes) listGithubPullConversation(c *httpx.Ctx) error {
	return h.pullRoute(c, func(a *pullAccess) (any, error) {
		return github.Conversation(c.Context(), h.Github.Client, a.token.Token, a.pull)
	})
}

func (h *routes) getGithubPullMergeBase(c *httpx.Ctx) error {
	return h.pullRoute(c, func(a *pullAccess) (any, error) {
		return github.GetMergeBase(c.Context(), h.Github.Client, a.token.Token, a.pull)
	})
}

type viewedFile struct {
	Path string `json:"path"`
}

func (h *routes) setViewed(c *httpx.Ctx, viewed bool) error {
	number, ok := pullNumber(c)
	if !ok {
		return nil
	}
	var body viewedFile
	if err := decode(c, &body); err != nil {
		return err
	}
	if body.Path == "" || len(body.Path) > 4096 {
		return notFound()
	}
	a, err := h.access(c, number)
	if err != nil {
		return err
	}
	if err := github.SetViewed(c.Context(), h.Github.Client, a.token.Token, a.pull, body.Path, viewed); err != nil {
		return h.failed(c.Context(), a, err)
	}
	return c.NoContent()
}

func (h *routes) markGithubFileViewed(c *httpx.Ctx) error   { return h.setViewed(c, true) }
func (h *routes) unmarkGithubFileViewed(c *httpx.Ctx) error { return h.setViewed(c, false) }

func (h *routes) listGithubProjectPulls(c *httpx.Ctx) error {
	query, rejection := parseListQuery(c.R.URL.RawQuery)
	ok := true
	if rejection != "" {
		httpx.PlainText(c.W, http.StatusBadRequest, rejection)
		return nil
	}
	workspace := c.Path("workspace_id")
	workspaceID, projectID, user, _, err := h.projectAccess(c, workspace, c.Path("project_id"))
	if err != nil {
		return err
	}
	var repository, label string
	err = h.db.Pool().QueryRowContext(c.Context(), "SELECT repository, label FROM github_project_connections "+
		"WHERE workspace_id = $1 AND project_id = $2", workspace, projectID.String()).Scan(&repository, &label)
	if errors.Is(err, sql.ErrNoRows) {
		return notFound()
	}
	if err != nil {
		return internal(err)
	}
	// The label tells the projects of one repository apart; a repository with one project lists all its PRs.
	var shared int64
	if err := h.db.Pool().QueryRowContext(c.Context(), "SELECT COUNT(*) FROM github_project_connections c "+
		"JOIN projects p ON p.id = c.project_id WHERE c.workspace_id = $1 AND lower(c.repository) = lower($2) "+
		"AND p.deleted_at IS NULL", workspace, repository).Scan(&shared); err != nil {
		return internal(err)
	}
	page := uint32(1)
	if query.cursor != nil {
		if page, ok = parseU32(*query.cursor); !ok {
			return notFound()
		}
	}
	if page < 1 || page > 40 {
		return notFound()
	}
	token, err := h.Github.UserToken(c.Context(), workspaceID, user)
	if err != nil {
		return github.TokenAPI(err)
	}
	var labelFilter *string
	if shared > 1 {
		labelFilter = &label
	}
	filter := github.FilterOpen
	if query.filter != nil {
		filter = *query.filter
	}
	search := ""
	if query.q != nil {
		search = *query.q
	}
	list, err := github.List(c.Context(), h.Github.Client, token.Token, strings.ToLower(repository), labelFilter, filter,
		search, page)
	if err != nil {
		if github.IsKind(err, github.Unauthorized) {
			_ = h.Github.MarkBroken(c.Context(), workspaceID, user, token.Token)
		}
		return github.APIError(err)
	}
	return c.OK(list)
}

// ---- writes: comments, threads, review, merge, branch ----

func unprocessable(code, title, detail string) *httpx.Error {
	return problem(http.StatusUnprocessableEntity, code, title, detail)
}

func (h *routes) createGithubReviewComment(c *httpx.Ctx) error {
	number, ok := pullNumber(c)
	if !ok {
		return nil
	}
	var body github.NewReviewComment
	if err := decode(c, &body); err != nil {
		return err
	}
	a, err := h.access(c, number)
	if err != nil {
		return err
	}
	if !body.Valid() {
		return unprocessable("invalid_review_comment", "Invalid comment",
			"Give a side (LEFT or RIGHT), a line, a body and a mode (pending or single).")
	}
	thread, err := github.AddComment(c.Context(), h.Github.Client, a.token.Token, a.pull, &body)
	switch {
	case err == nil:
		return c.OK(thread)
	case github.IsKind(err, github.Conflict):
		return problem(http.StatusConflict, "pull_head_changed", "New commits",
			"New commits were pushed. Refresh to comment on the latest changes.")
	}
	return h.failed(c.Context(), a, err)
}

type commentBody struct {
	Body string `json:"body"`
}

func checkBody(body commentBody) error {
	if strings.TrimSpace(body.Body) == "" || len(body.Body) > 65_536 {
		return unprocessable("invalid_review_comment", "Invalid comment", "Write a comment first.")
	}
	return nil
}

// checkNode is check_node: the comment or thread node must belong to the pull request in the URL, whose project
// the member can see.
func (h *routes) checkNode(c *httpx.Ctx, a *pullAccess, node string) error {
	if !github.ValidNodeID(node) {
		return notFound()
	}
	inPull, err := github.NodeInPull(c.Context(), h.Github.Client, a.token.Token, a.pull, node)
	if err != nil {
		return h.failed(c.Context(), a, err)
	}
	if !inPull {
		return notFound()
	}
	return nil
}

// nodeRoute runs a write on one comment or thread node: the path, the body (when body is not nil), access, then
// the node check.
func (h *routes) nodeRoute(c *httpx.Ctx, node string, body *commentBody, run func(a *pullAccess) error) error {
	number, ok := pullNumber(c)
	if !ok {
		return nil
	}
	if body != nil {
		if err := decode(c, body); err != nil {
			return err
		}
	}
	a, err := h.access(c, number)
	if err != nil {
		return err
	}
	if err := h.checkNode(c, a, c.Path(node)); err != nil {
		return err
	}
	if body != nil {
		if err := checkBody(*body); err != nil {
			return err
		}
	}
	return run(a)
}

func (h *routes) replyGithubReviewThread(c *httpx.Ctx) error {
	var body commentBody
	return h.nodeRoute(c, "thread_id", &body, func(a *pullAccess) error {
		comment, err := github.Reply(c.Context(), h.Github.Client, a.token.Token, a.pull, c.Path("thread_id"), body.Body)
		if err != nil {
			return h.failed(c.Context(), a, err)
		}
		return c.OK(comment)
	})
}

func (h *routes) updateGithubReviewComment(c *httpx.Ctx) error {
	var body commentBody
	return h.nodeRoute(c, "comment_id", &body, func(a *pullAccess) error {
		comment, err := github.UpdateComment(c.Context(), h.Github.Client, a.token.Token, c.Path("comment_id"), body.Body)
		if err != nil {
			return h.failed(c.Context(), a, err)
		}
		return c.OK(comment)
	})
}

func (h *routes) deleteGithubReviewComment(c *httpx.Ctx) error {
	return h.nodeRoute(c, "comment_id", nil, func(a *pullAccess) error {
		if err := github.DeleteComment(c.Context(), h.Github.Client, a.token.Token, c.Path("comment_id")); err != nil {
			return h.failed(c.Context(), a, err)
		}
		return c.NoContent()
	})
}

func (h *routes) setResolved(c *httpx.Ctx, resolved bool) error {
	return h.nodeRoute(c, "thread_id", nil, func(a *pullAccess) error {
		thread, err := github.SetResolved(c.Context(), h.Github.Client, a.token.Token, c.Path("thread_id"), resolved)
		if err != nil {
			return h.failed(c.Context(), a, err)
		}
		return c.OK(thread)
	})
}

func (h *routes) resolveGithubReviewThread(c *httpx.Ctx) error   { return h.setResolved(c, true) }
func (h *routes) unresolveGithubReviewThread(c *httpx.Ctx) error { return h.setResolved(c, false) }

func (h *routes) submitGithubReview(c *httpx.Ctx) error {
	number, ok := pullNumber(c)
	if !ok {
		return nil
	}
	var body github.SubmitReview
	if err := decode(c, &body); err != nil {
		return err
	}
	a, err := h.access(c, number)
	if err != nil {
		return err
	}
	if (body.Event != "COMMENT" && body.Event != "APPROVE" && body.Event != "REQUEST_CHANGES") || len(body.Body) > 65_536 {
		return unprocessable("invalid_review", "Invalid review", "Choose Comment, Approve or Request changes.")
	}
	refusal, err := github.Submit(c.Context(), h.Github.Client, a.token.Token, a.pull, &body)
	switch {
	case err != nil:
		return h.failed(c.Context(), a, err)
	case refusal == github.RefusedOwnPull:
		return unprocessable("cannot_review_own_pull", "Your own pull request",
			"You cannot approve or request changes on your own pull request.")
	case refusal == github.RefusedEmpty:
		return unprocessable("review_empty", "Empty review", "Write a summary or add comments first.")
	}
	return c.NoContent()
}

func (h *routes) discardGithubReview(c *httpx.Ctx) error {
	number, ok := pullNumber(c)
	if !ok {
		return nil
	}
	a, err := h.access(c, number)
	if err != nil {
		return err
	}
	discarded, err := github.Discard(c.Context(), h.Github.Client, a.token.Token, a.pull)
	switch {
	case err != nil:
		return h.failed(c.Context(), a, err)
	case !discarded:
		return problem(http.StatusNotFound, "no_pending_review", "No pending review",
			"You have no pending review on this pull request.")
	}
	return c.NoContent()
}

func (h *routes) mergeGithubPull(c *httpx.Ctx) error {
	number, ok := pullNumber(c)
	if !ok {
		return nil
	}
	var body github.MergePull
	if err := decode(c, &body); err != nil {
		return err
	}
	a, err := h.access(c, number)
	if err != nil {
		return err
	}
	shaOK := len(body.ExpectedHeadSHA) >= 1 && len(body.ExpectedHeadSHA) <= 64 && github.AllAlnum(body.ExpectedHeadSHA)
	if (body.Method != "merge" && body.Method != "squash" && body.Method != "rebase") || !shaOK {
		return unprocessable("invalid_merge", "Invalid merge", "Choose merge, squash or rebase.")
	}
	result, err := github.Merge(c.Context(), h.Github.Client, a.token.Token, a.pull, &body)
	var githubErr *github.Error
	switch {
	case err == nil:
		return c.OK(result)
	case github.IsKind(err, github.Conflict):
		return problem(http.StatusConflict, "pull_head_changed", "New commits",
			"New commits were pushed. Refresh before you merge.")
	case errors.As(err, &githubErr) && githubErr.Kind == github.MethodNotAllowed:
		return unprocessable("merge_blocked", "Cannot merge", "GitHub says: "+githubErr.Message)
	}
	return h.failed(c.Context(), a, err)
}

func (h *routes) deleteGithubPullBranch(c *httpx.Ctx) error {
	number, ok := pullNumber(c)
	if !ok {
		return nil
	}
	a, err := h.access(c, number)
	if err != nil {
		return err
	}
	deleted, err := github.DeleteBranch(c.Context(), h.Github.Client, a.token.Token, a.pull)
	switch {
	case err != nil:
		return h.failed(c.Context(), a, err)
	case !deleted:
		return unprocessable("branch_not_deletable", "Branch stays",
			"Only the branch of a merged pull request in this repository can be deleted here.")
	}
	return c.NoContent()
}

// parseU32 is str::parse::<u32>: digits with an optional leading +.
func parseU32(text string) (uint32, bool) {
	digits := strings.TrimPrefix(text, "+")
	if digits == "" || digits[0] == '+' || digits[0] == '-' {
		return 0, false
	}
	n, err := strconv.ParseUint(digits, 10, 32)
	return uint32(n), err == nil
}
