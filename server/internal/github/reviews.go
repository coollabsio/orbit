package github

// Writing to a pull request as the member: review comments, replies, threads, the review itself, merge
// and branch delete. Pending comments use GitHub's own pending review, so a review started in Orbit continues on
// GitHub and back.

import (
	"context"
	"net/http"
	"strconv"
	"strings"
)

// ValidNodeID is valid_node_id: GitHub node ids are letters, digits, _, - and =.
func ValidNodeID(id string) bool {
	if len(id) < 1 || len(id) > 100 {
		return false
	}
	for i := 0; i < len(id); i++ {
		if !isAlnum(id[i]) && id[i] != '_' && id[i] != '-' && id[i] != '=' {
			return false
		}
	}
	return true
}

const nodePullQuery = "query NodePull($id: ID!) { node(id: $id) { __typename " +
	"... on PullRequestReviewComment { pullRequest { number repository { nameWithOwner } } } " +
	"... on PullRequestReviewThread { pullRequest { number repository { nameWithOwner } } } } }"

// NodeInPull is node_in_pull: whether a review comment or thread (a node id from the client) belongs to this pull
// request. Orbit checks the pull request in the URL against the member's projects, so a node of another pull
// request must not pass.
func NodeInPull(ctx context.Context, github *Client, token string, pull PullRef, id string) (bool, error) {
	data, err := github.GraphQL(ctx, token, nodePullQuery, map[string]any{"id": id})
	if err != nil {
		return false, err
	}
	pr := at(data, "node", "pullRequest")
	number, ok := asI64(at(pr, "number"))
	name, nameOK := asStr(at(pr, "repository", "nameWithOwner"))
	return ok && number == pull.Number && nameOK && asciiLower(name) == asciiLower(pull.Owner+"/"+pull.Repo), nil
}

// basics is what a write needs to know about the pull request.
type basics struct {
	id       string
	headSHA  string
	isAuthor bool
}

const basicsQuery = `query PullBasics($owner: String!, $repo: String!, $number: Int!) {
  viewer { login }
  repository(owner: $owner, name: $repo) { pullRequest(number: $number) { id headRefOid author { login } } }
}`

func getBasics(ctx context.Context, github *Client, token string, pull PullRef) (*basics, error) {
	data, err := github.GraphQL(ctx, token, basicsQuery, pull.variables())
	if err != nil {
		return nil, err
	}
	pr := at(data, "repository", "pullRequest")
	id, ok := asStr(at(pr, "id"))
	if !ok {
		return nil, githubError(NotFound)
	}
	author, authorOK := asStr(at(pr, "author", "login"))
	viewer, viewerOK := asStr(at(data, "viewer", "login"))
	return &basics{
		id:       id,
		headSHA:  text(at(pr, "headRefOid")),
		isAuthor: authorOK && viewerOK && author == viewer,
	}, nil
}

const pendingQuery = `query PendingReview($owner: String!, $repo: String!, $number: Int!) {
  repository(owner: $owner, name: $repo) { pullRequest(number: $number) {
    reviews(states: [PENDING], first: 20) { nodes { id viewerDidAuthor comments { totalCount } } }
  } }
}`

// GetPendingReview is pending_review: the member's own pending review, if they started one (in Orbit or on GitHub).
func GetPendingReview(ctx context.Context, github *Client, token string, pull PullRef) (*PendingReview, error) {
	data, err := github.GraphQL(ctx, token, pendingQuery, pull.variables())
	if err != nil {
		return nil, err
	}
	for _, node := range list(at(data, "repository", "pullRequest", "reviews", "nodes")) {
		if !isTrue(at(node, "viewerDidAuthor")) {
			continue
		}
		id, ok := asStr(at(node, "id"))
		if !ok {
			return nil, nil
		}
		count, _ := asI64(at(node, "comments", "totalCount"))
		return &PendingReview{ID: id, CommentCount: count}, nil
	}
	return nil, nil
}

const addReviewMutation = `mutation AddReview($pullId: ID!, $commit: GitObjectID!, $event: PullRequestReviewEvent, $body: String) {
  addPullRequestReview(input: { pullRequestId: $pullId, commitOID: $commit, event: $event, body: $body }) { pullRequestReview { id } }
}`

func addReview(ctx context.Context, github *Client, token string, b *basics, event, body *string) (string, error) {
	data, err := github.GraphQL(ctx, token, addReviewMutation, map[string]any{"pullId": b.id, "commit": b.headSHA,
		"event": event, "body": body})
	if err != nil {
		return "", err
	}
	id, ok := asStr(at(data, "addPullRequestReview", "pullRequestReview", "id"))
	if !ok {
		return "", &Error{Kind: Unexpected, Status: 200}
	}
	return id, nil
}

// NewReviewComment is GithubNewReviewComment.
type NewReviewComment struct {
	Path string `json:"path"`
	// LEFT (old file) or RIGHT (new file).
	Side      string  `json:"side"`
	Line      int64   `json:"line"`
	StartSide *string `json:"start_side"`
	StartLine *int64  `json:"start_line"`
	// Markdown.
	Body string `json:"body"`
	// pending (in the member's review, seen when it is submitted) or single (posted now).
	Mode string `json:"mode"`
	// The head commit of the diff the member commented on. When the pull request has moved on, the comment is
	// refused (409) instead of landing on another line.
	HeadSHA *string `json:"head_sha"`
}

// Valid: sides are LEFT/RIGHT, lines positive, a range starts before it ends, the body is not empty.
func (c *NewReviewComment) Valid() bool {
	side := func(value string) bool { return value == "LEFT" || value == "RIGHT" }
	return side(c.Side) &&
		(c.StartSide == nil || side(*c.StartSide)) &&
		c.Line > 0 &&
		(c.StartLine == nil || *c.StartLine > 0 && *c.StartLine <= c.Line) &&
		(c.StartLine != nil) == (c.StartSide != nil) &&
		strings.TrimSpace(c.Body) != "" &&
		len(c.Body) <= 65_536 &&
		c.Path != "" &&
		len(c.Path) <= 4096 &&
		(c.Mode == "pending" || c.Mode == "single") &&
		(c.HeadSHA == nil || len(*c.HeadSHA) >= 1 && len(*c.HeadSHA) <= 64 && AllAlnum(*c.HeadSHA))
}

const addThreadMutation = "mutation AddThread($reviewId: ID!, $path: String!, $line: Int!, $side: DiffSide!, $startLine: Int, $startSide: DiffSide, $body: String!) {\n" +
	"  addPullRequestReviewThread(input: { pullRequestReviewId: $reviewId, path: $path, line: $line, side: $side, startLine: $startLine, startSide: $startSide, body: $body, subjectType: LINE }) {\n" +
	"    thread { " + threadFields + " }\n  }\n}"

// AddComment is reviews::add_comment.
func AddComment(ctx context.Context, github *Client, token string, pull PullRef, comment *NewReviewComment) (*ReviewThread, error) {
	b, err := getBasics(ctx, github, token, pull)
	if err != nil {
		return nil, err
	}
	if comment.HeadSHA != nil && *comment.HeadSHA != b.headSHA {
		return nil, &Error{Kind: Conflict, Message: "New commits were pushed."}
	}
	if comment.Mode == "single" {
		body := map[string]any{"commit_id": b.headSHA, "path": comment.Path, "body": comment.Body, "line": comment.Line,
			"side": comment.Side}
		if comment.StartLine != nil && comment.StartSide != nil {
			body["start_line"] = *comment.StartLine
			body["start_side"] = *comment.StartSide
		}
		created, err := github.Rest(ctx, token, http.MethodPost, "repos/"+pull.Owner+"/"+pull.Repo+"/pulls/"+
			strconv.FormatInt(pull.Number, 10)+"/comments", body)
		if err != nil {
			return nil, err
		}
		id, ok := asI64(at(created, "id"))
		if !ok {
			return nil, &Error{Kind: Unexpected, Status: 201}
		}
		// REST answers with the comment; the API answers with its thread.
		threads, err := Threads(ctx, github, token, pull)
		if err != nil {
			return nil, err
		}
		for _, thread := range threads {
			for _, item := range thread.Comments {
				if item.DatabaseID == id {
					return &thread, nil
				}
			}
		}
		return nil, &Error{Kind: Unexpected, Status: 201}
	}
	pending, err := GetPendingReview(ctx, github, token, pull)
	if err != nil {
		return nil, err
	}
	var review string
	if pending != nil {
		review = pending.ID
	} else if review, err = addReview(ctx, github, token, b, nil, nil); err != nil {
		return nil, err
	}
	data, err := github.GraphQL(ctx, token, addThreadMutation, map[string]any{
		"reviewId": review, "path": comment.Path, "line": comment.Line, "side": comment.Side,
		"startLine": comment.StartLine, "startSide": comment.StartSide, "body": comment.Body,
	})
	if err != nil {
		return nil, err
	}
	thread := at(data, "addPullRequestReviewThread", "thread")
	if thread == nil {
		return nil, &Error{Kind: Unprocessable, Message: "GitHub could not add the comment on this line."}
	}
	result := reviewThread(thread)
	return &result, nil
}

const addReplyMutation = "mutation AddReply($threadId: ID!, $body: String!, $reviewId: ID) {\n" +
	"  addPullRequestReviewThreadReply(input: { pullRequestReviewThreadId: $threadId, body: $body, pullRequestReviewId: $reviewId }) {\n" +
	"    comment { " + commentFields + " }\n  }\n}"

// Reply is reviews::reply: with a pending review it goes into that review, as on GitHub.
func Reply(ctx context.Context, github *Client, token string, pull PullRef, thread, body string) (*ReviewComment, error) {
	pending, err := GetPendingReview(ctx, github, token, pull)
	if err != nil {
		return nil, err
	}
	var review *string
	if pending != nil {
		review = &pending.ID
	}
	data, err := github.GraphQL(ctx, token, addReplyMutation, map[string]any{"threadId": thread, "body": body,
		"reviewId": review})
	if err != nil {
		return nil, err
	}
	comment := at(data, "addPullRequestReviewThreadReply", "comment")
	if comment == nil {
		return nil, githubError(NotFound)
	}
	result := reviewComment(comment)
	return &result, nil
}

const updateCommentMutation = "mutation UpdateComment($id: ID!, $body: String!) {\n" +
	"  updatePullRequestReviewComment(input: { pullRequestReviewCommentId: $id, body: $body }) { pullRequestReviewComment { " +
	commentFields + " } }\n}"

// UpdateComment is reviews::update_comment.
func UpdateComment(ctx context.Context, github *Client, token, id, body string) (*ReviewComment, error) {
	data, err := github.GraphQL(ctx, token, updateCommentMutation, map[string]any{"id": id, "body": body})
	if err != nil {
		return nil, err
	}
	comment := at(data, "updatePullRequestReviewComment", "pullRequestReviewComment")
	if comment == nil {
		return nil, githubError(NotFound)
	}
	result := reviewComment(comment)
	return &result, nil
}

// DeleteComment is reviews::delete_comment.
func DeleteComment(ctx context.Context, github *Client, token, id string) error {
	_, err := github.GraphQL(ctx, token,
		"mutation DeleteComment($id: ID!) { deletePullRequestReviewComment(input: { id: $id }) { pullRequestReview { id } } }",
		map[string]any{"id": id})
	return err
}

const (
	resolveMutation   = "mutation ResolveThread($id: ID!) { resolveReviewThread(input: { threadId: $id }) { thread { " + threadFields + " } } }"
	unresolveMutation = "mutation UnresolveThread($id: ID!) { unresolveReviewThread(input: { threadId: $id }) { thread { " + threadFields + " } } }"
)

// SetResolved is reviews::set_resolved.
func SetResolved(ctx context.Context, github *Client, token, thread string, resolved bool) (*ReviewThread, error) {
	query, field := unresolveMutation, "unresolveReviewThread"
	if resolved {
		query, field = resolveMutation, "resolveReviewThread"
	}
	data, err := github.GraphQL(ctx, token, query, map[string]any{"id": thread})
	if err != nil {
		return nil, err
	}
	node := at(data, field, "thread")
	if node == nil {
		return nil, githubError(NotFound)
	}
	result := reviewThread(node)
	return &result, nil
}

// SubmitReview is GithubSubmitReview.
type SubmitReview struct {
	// COMMENT, APPROVE or REQUEST_CHANGES.
	Event string `json:"event"`
	// The review summary (markdown); may be empty for an approval.
	Body string `json:"body"`
}

// ReviewRefusal is why a review cannot be submitted, before GitHub is asked.
type ReviewRefusal int

const (
	ReviewAccepted ReviewRefusal = iota
	RefusedOwnPull
	RefusedEmpty
)

// Submit is reviews::submit_review: it submits the member's pending review, or makes a new review with the event
// when there is none.
func Submit(ctx context.Context, github *Client, token string, pull PullRef, review *SubmitReview) (ReviewRefusal, error) {
	b, err := getBasics(ctx, github, token, pull)
	if err != nil {
		return 0, err
	}
	if b.isAuthor && review.Event != "COMMENT" {
		return RefusedOwnPull, nil
	}
	pending, err := GetPendingReview(ctx, github, token, pull)
	if err != nil {
		return 0, err
	}
	if review.Event != "APPROVE" && strings.TrimSpace(review.Body) == "" && (pending == nil || pending.CommentCount == 0) {
		return RefusedEmpty, nil
	}
	if pending != nil {
		_, err = github.GraphQL(ctx, token,
			"mutation SubmitReview($reviewId: ID!, $event: PullRequestReviewEvent!, $body: String) { submitPullRequestReview(input: { pullRequestReviewId: $reviewId, event: $event, body: $body }) { pullRequestReview { id } } }",
			map[string]any{"reviewId": pending.ID, "event": review.Event, "body": review.Body})
	} else {
		_, err = addReview(ctx, github, token, b, &review.Event, &review.Body)
	}
	return ReviewAccepted, err
}

// Discard is reviews::discard_review: it deletes the member's pending review and its comments; false when there is
// none.
func Discard(ctx context.Context, github *Client, token string, pull PullRef) (bool, error) {
	pending, err := GetPendingReview(ctx, github, token, pull)
	if err != nil || pending == nil {
		return false, err
	}
	_, err = github.GraphQL(ctx, token,
		"mutation DeleteReview($id: ID!) { deletePullRequestReview(input: { pullRequestReviewId: $id }) { pullRequestReview { id } } }",
		map[string]any{"id": pending.ID})
	return err == nil, err
}

// MergePull is GithubMergePull.
type MergePull struct {
	// merge, squash or rebase.
	Method        string  `json:"method"`
	CommitTitle   *string `json:"commit_title"`
	CommitMessage *string `json:"commit_message"`
	// The head commit the member saw; GitHub refuses the merge when new commits came in.
	ExpectedHeadSHA string `json:"expected_head_sha"`
}

// MergeResult is GithubMergeResult.
type MergeResult struct {
	// The merge commit.
	SHA string `json:"sha"`
}

// Merge is reviews::merge.
func Merge(ctx context.Context, github *Client, token string, pull PullRef, merge *MergePull) (*MergeResult, error) {
	body := map[string]any{"merge_method": merge.Method, "sha": merge.ExpectedHeadSHA}
	if merge.CommitTitle != nil && strings.TrimSpace(*merge.CommitTitle) != "" {
		body["commit_title"] = *merge.CommitTitle
	}
	if merge.CommitMessage != nil {
		body["commit_message"] = *merge.CommitMessage
	}
	reply, err := github.Rest(ctx, token, http.MethodPut, pull.rest("/merge"), body)
	if err != nil {
		return nil, err
	}
	return &MergeResult{SHA: text(at(reply, "sha"))}, nil
}

// DeleteBranch is reviews::delete_branch: it deletes the head branch of a merged pull request whose branch is in
// the same repository; false when that is not so.
func DeleteBranch(ctx context.Context, github *Client, token string, pull PullRef) (bool, error) {
	reply, err := github.Rest(ctx, token, http.MethodGet, pull.rest(""), nil)
	if err != nil {
		return false, err
	}
	head, headOK := asStr(at(reply, "head", "repo", "full_name"))
	base, baseOK := asStr(at(reply, "base", "repo", "full_name"))
	sameRepo := headOK == baseOK && strings.ToLower(head) == strings.ToLower(base)
	branch := text(at(reply, "head", "ref"))
	if !isTrue(at(reply, "merged")) || !sameRepo || branch == "" {
		return false, nil
	}
	segments := strings.Split(branch, "/")
	for i, segment := range segments {
		segments[i] = pathSegment(segment)
	}
	if err := github.RestEmpty(ctx, token, http.MethodDelete, "repos/"+pull.Owner+"/"+pull.Repo+"/git/refs/heads/"+
		strings.Join(segments, "/"), nil); err != nil {
		return false, err
	}
	return true, nil
}
