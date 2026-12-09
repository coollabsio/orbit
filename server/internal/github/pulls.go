package github

// Reading pull requests from GitHub with the member's token, in the shapes the Orbit API returns.
// Nothing here is stored: every answer comes from GitHub and is that member's view.

import (
	"context"
	"encoding/base64"
	"net/http"
	"sort"
	"strconv"
	"strings"
	"time"
	"unicode/utf8"
)

const (
	// maxFilePages is GitHub's own limit for the files of one pull request.
	maxFilePages = 30
	listPageSize = 25
	// maxContentBytes: larger files are not shown in Orbit (open them on GitHub).
	maxContentBytes = 1024 * 1024
)

// PullRef is `owner/repo` and the number of one pull request; names are already checked.
type PullRef struct {
	Owner  string
	Repo   string
	Number int64
}

// Repository is `owner/repo`, lower-case: the key Orbit's project connections use.
func (p PullRef) Repository() string { return strings.ToLower(p.Owner + "/" + p.Repo) }

func (p PullRef) rest(rest string) string {
	return "repos/" + p.Owner + "/" + p.Repo + "/pulls/" + strconv.FormatInt(p.Number, 10) + rest
}

func (p PullRef) variables() map[string]any {
	return map[string]any{"owner": p.Owner, "repo": p.Repo, "number": p.Number}
}

// ValidName is valid_name: a GitHub owner or repository name of letters, digits, -, _ and ., not . or ..
func ValidName(name string) bool {
	if len(name) < 1 || len(name) > 100 || name == "." || name == ".." {
		return false
	}
	for i := 0; i < len(name); i++ {
		if !isAlnum(name[i]) && name[i] != '-' && name[i] != '_' && name[i] != '.' {
			return false
		}
	}
	return true
}

// ValidFilePath is valid_file_path: a path inside the repository, for contents: no empty, . or .. segments, no ?,
// #, \ or NUL.
func ValidFilePath(path string) bool {
	if path == "" || len(path) > 4096 || strings.ContainsAny(path, "?#\\\x00") {
		return false
	}
	for _, segment := range strings.Split(path, "/") {
		if segment == "" || segment == "." || segment == ".." {
			return false
		}
	}
	return true
}

func isAlnum(c byte) bool {
	return 'a' <= c && c <= 'z' || 'A' <= c && c <= 'Z' || '0' <= c && c <= '9'
}

// AllAlnum is `!value.is_empty()`-free `value.bytes().all(is_ascii_alphanumeric)`.
func AllAlnum(value string) bool {
	for i := 0; i < len(value); i++ {
		if !isAlnum(value[i]) {
			return false
		}
	}
	return true
}

type Actor struct {
	Login     string `json:"login"`
	AvatarURL string `json:"avatar_url"`
}

// PullSummary is GithubPullSummary.
type PullSummary struct {
	Repository string `json:"repository"`
	Number     int64  `json:"number"`
	Title      string `json:"title"`
	// open, draft, merged or closed.
	State  string `json:"state"`
	Author Actor  `json:"author"`
	// Unix milliseconds.
	UpdatedAt int64 `json:"updated_at"`
	Comments  int64 `json:"comments"`
}

// PullList is GithubPullList.
type PullList struct {
	Items []PullSummary `json:"items"`
	// Pass back as cursor for the next page; null on the last page.
	NextCursor *string `json:"next_cursor"`
}

type CheckRun struct {
	Name string `json:"name"`
	// success, failure, pending or neutral.
	State string  `json:"state"`
	URL   *string `json:"url"`
}

type ChecksSummary struct {
	// success, failure, pending or none.
	State string     `json:"state"`
	Runs  []CheckRun `json:"runs"`
}

type MergeInfo struct {
	// The merge methods the repository allows: merge, squash, rebase.
	Methods []string `json:"methods"`
	// mergeable, conflicting or unknown (GitHub still computes it).
	Mergeable string `json:"mergeable"`
	// Why merging is not possible now, for the person.
	BlockedReason *string `json:"blocked_reason"`
	DefaultMethod *string `json:"default_method"`
}

type PullViewer struct {
	// The member's GitHub login.
	Login      string `json:"login"`
	CanComment bool   `json:"can_comment"`
	CanReview  bool   `json:"can_review"`
	CanMerge   bool   `json:"can_merge"`
	IsAuthor   bool   `json:"is_author"`
}

type PullTaskRef struct {
	TaskID string `json:"task_id"`
	Title  string `json:"title"`
}

// PullDetail is GithubPullDetail.
type PullDetail struct {
	Repository string `json:"repository"`
	Number     int64  `json:"number"`
	// GitHub's node id of the pull request.
	NodeID string `json:"node_id"`
	Title  string `json:"title"`
	// Markdown.
	Body         string        `json:"body"`
	State        string        `json:"state"`
	Author       Actor         `json:"author"`
	BaseRef      string        `json:"base_ref"`
	HeadRef      string        `json:"head_ref"`
	BaseSHA      string        `json:"base_sha"`
	HeadSHA      string        `json:"head_sha"`
	Additions    int64         `json:"additions"`
	Deletions    int64         `json:"deletions"`
	ChangedFiles int64         `json:"changed_files"`
	HTMLURL      string        `json:"html_url"`
	Checks       ChecksSummary `json:"checks"`
	Merge        MergeInfo     `json:"merge"`
	Viewer       PullViewer    `json:"viewer"`
	// Orbit tasks linked to this pull request that the member can see.
	Tasks []PullTaskRef `json:"tasks"`
}

type PullFile struct {
	Path         string  `json:"path"`
	PreviousPath *string `json:"previous_path"`
	// GitHub's status: added, removed, modified, renamed, copied, changed or unchanged.
	Status    string `json:"status"`
	Additions int64  `json:"additions"`
	Deletions int64  `json:"deletions"`
	// The unified diff hunks; null when GitHub does not send them (binary or very large files).
	Patch  *string `json:"patch"`
	Viewed bool    `json:"viewed"`
}

type FileContents struct {
	// null for binary files and files over 1 MiB.
	Text *string `json:"text"`
}

type ReviewComment struct {
	// GitHub's node id.
	ID         string `json:"id"`
	DatabaseID int64  `json:"database_id"`
	Author     Actor  `json:"author"`
	Body       string `json:"body"`
	// Unix milliseconds.
	CreatedAt int64 `json:"created_at"`
	// In the member's pending review (not visible to others yet).
	Pending bool `json:"pending"`
	CanEdit bool `json:"can_edit"`
}

type ReviewThread struct {
	ID   string `json:"id"`
	Path string `json:"path"`
	// LEFT (the old file) or RIGHT (the new file).
	Side string `json:"side"`
	// null when the thread is outdated and no longer on a line.
	Line       *int64          `json:"line"`
	StartLine  *int64          `json:"start_line"`
	StartSide  *string         `json:"start_side"`
	IsResolved bool            `json:"is_resolved"`
	IsOutdated bool            `json:"is_outdated"`
	CanResolve bool            `json:"can_resolve"`
	CanReply   bool            `json:"can_reply"`
	Comments   []ReviewComment `json:"comments"`
}

type PendingReview struct {
	ID           string `json:"id"`
	CommentCount int64  `json:"comment_count"`
}

type PullThreads struct {
	Threads       []ReviewThread `json:"threads"`
	PendingReview *PendingReview `json:"pending_review"`
}

type PullTimelineItem struct {
	// comment or review.
	Kind      string `json:"kind"`
	Author    Actor  `json:"author"`
	Body      string `json:"body"`
	CreatedAt int64  `json:"created_at"`
	// For reviews: approved, changes_requested or commented.
	ReviewState *string `json:"review_state"`
}

// millis is a GitHub ISO 8601 time as Unix milliseconds (0 when missing or unreadable).
func millis(value any) int64 {
	s, ok := asStr(value)
	if !ok {
		return 0
	}
	t, err := time.Parse(time.RFC3339Nano, s)
	if err != nil {
		return 0
	}
	return t.UnixMilli()
}

// actor is a GraphQL author (null for deleted accounts: "ghost", as GitHub shows).
func actor(value any) Actor {
	avatar, ok := asStr(at(value, "avatarUrl"))
	if !ok {
		avatar = text(at(value, "avatar_url"))
	}
	return Actor{Login: strOr(at(value, "login"), "ghost"), AvatarURL: avatar}
}

func pullState(state string, draft, merged bool) string {
	switch {
	case merged:
		return "merged"
	case asciiLower(state) == "closed":
		return "closed"
	case draft:
		return "draft"
	}
	return "open"
}

// PullFilter is the search filter of the project PR list.
type PullFilter string

const (
	FilterOpen   PullFilter = "open"
	FilterReview PullFilter = "review"
	FilterMine   PullFilter = "mine"
	FilterMerged PullFilter = "merged"
	FilterClosed PullFilter = "closed"
)

// searchQuery is the GitHub search query for a project's pull requests.
func searchQuery(repository string, label *string, filter PullFilter, search string) string {
	parts := []string{"is:pr", "repo:" + repository}
	if label != nil && *label != "" {
		parts = append(parts, "label:\""+strings.ReplaceAll(*label, "\"", "")+"\"")
	}
	switch filter {
	case FilterReview:
		parts = append(parts, "is:open review-requested:@me")
	case FilterMine:
		parts = append(parts, "is:open author:@me")
	case FilterMerged:
		parts = append(parts, "is:merged")
	case FilterClosed:
		parts = append(parts, "is:closed is:unmerged")
	default:
		parts = append(parts, "is:open")
	}
	// Free text only: a qualifier (repo:, org:, -repo:…) could widen the search past this repository.
	var words []string
	for _, word := range strings.Fields(search) {
		if !strings.Contains(word, ":") {
			words = append(words, word)
		}
	}
	if joined := strings.Join(words, " "); joined != "" {
		parts = append(parts, takeChars(joined, 200))
	}
	return strings.Join(parts, " ")
}

// takeChars is `text.chars().take(n).collect()`.
func takeChars(text string, n int) string {
	count := 0
	for i := range text {
		if count == n {
			return text[:i]
		}
		count++
	}
	return text
}

// List is pulls::list.
func List(ctx context.Context, github *Client, token, repository string, label *string, filter PullFilter,
	search string, page uint32) (*PullList, error) {
	path := "search/issues?" + formPairs([][2]string{
		{"q", searchQuery(repository, label, filter, search)},
		{"sort", "updated"},
		{"order", "desc"},
		{"per_page", strconv.Itoa(listPageSize)},
		{"page", strconv.FormatUint(uint64(page), 10)},
	})
	reply, err := github.Rest(ctx, token, http.MethodGet, path, nil)
	if err != nil {
		return nil, err
	}
	own := "/repos/" + repository
	items := []PullSummary{}
	returned := 0
	if raw, ok := at(reply, "items").([]any); ok {
		returned = len(raw)
		for _, item := range raw {
			// only this repository's pull requests, whatever the search matched
			url, ok := asStr(at(item, "repository_url"))
			if !ok || !strings.HasSuffix(strings.ToLower(url), own) {
				continue
			}
			draft, _ := asBool(at(item, "draft"))
			items = append(items, PullSummary{
				Repository: repository,
				Number:     integer(at(item, "number")),
				Title:      text(at(item, "title")),
				State:      pullState(strOr(at(item, "state"), "open"), draft, at(item, "pull_request", "merged_at") != nil),
				Author:     actor(at(item, "user")),
				UpdatedAt:  millis(at(item, "updated_at")),
				Comments:   integer(at(item, "comments")),
			})
		}
	}
	total, _ := asI64(at(reply, "total_count"))
	// GitHub search returns at most 1,000 results.
	seen := int64(page) * listPageSize
	result := &PullList{Items: items}
	if seen < min(total, 1000) && returned == listPageSize {
		next := strconv.FormatUint(uint64(page)+1, 10)
		result.NextCursor = &next
	}
	return result, nil
}

const detailQuery = `query PullDetail($owner: String!, $repo: String!, $number: Int!) {
  viewer { login }
  repository(owner: $owner, name: $repo) {
    mergeCommitAllowed squashMergeAllowed rebaseMergeAllowed viewerDefaultMergeMethod viewerPermission
    pullRequest(number: $number) {
      id number title body state isDraft merged locked url additions deletions changedFiles
      baseRefName headRefName baseRefOid headRefOid mergeable mergeStateStatus
      author { login avatarUrl }
      commits(last: 1) { nodes { commit { statusCheckRollup { state contexts(first: 100) { nodes {
        __typename
        ... on CheckRun { name conclusion status detailsUrl }
        ... on StatusContext { context state targetUrl }
      } } } } } }
    }
  }
}`

func checkState(value string) string {
	switch strings.ToUpper(value) {
	case "SUCCESS":
		return "success"
	case "FAILURE", "ERROR", "TIMED_OUT", "CANCELLED", "ACTION_REQUIRED", "STARTUP_FAILURE":
		return "failure"
	case "NEUTRAL", "SKIPPED", "STALE":
		return "neutral"
	}
	return "pending"
}

func checks(rollup any) ChecksSummary {
	runs := []CheckRun{}
	for _, node := range list(at(rollup, "contexts", "nodes")) {
		if equalsStr(at(node, "__typename"), "CheckRun") {
			state := "pending"
			if equalsStr(at(node, "status"), "COMPLETED") {
				state = checkState(strOr(at(node, "conclusion"), "NEUTRAL"))
			}
			runs = append(runs, CheckRun{Name: text(at(node, "name")), State: state, URL: optStr(at(node, "detailsUrl"))})
		} else {
			runs = append(runs, CheckRun{Name: text(at(node, "context")),
				State: checkState(strOr(at(node, "state"), "PENDING")), URL: optStr(at(node, "targetUrl"))})
		}
	}
	has := func(state string) bool {
		for _, run := range runs {
			if run.State == state {
				return true
			}
		}
		return false
	}
	state := "none"
	switch {
	case rollup == nil:
	case has("failure"):
		state = "failure"
	case has("pending"):
		state = "pending"
	default:
		state = checkState(strOr(at(rollup, "state"), "SUCCESS"))
	}
	return ChecksSummary{State: state, Runs: runs}
}

func blockedReason(status string, draft bool) *string {
	var reason string
	switch {
	case draft:
		reason = "This pull request is a draft."
	case status == "DIRTY":
		reason = "This branch has conflicts."
	case status == "BLOCKED":
		reason = "Branch protection blocks merging."
	case status == "BEHIND":
		reason = "This branch is out of date with the base branch."
	case status == "UNKNOWN":
		reason = "GitHub is still checking whether this can be merged."
	case status == "DRAFT":
		reason = "This pull request is a draft."
	default:
		return nil
	}
	return &reason
}

// Detail is pulls::detail.
func Detail(ctx context.Context, github *Client, token string, pull PullRef) (*PullDetail, error) {
	data, err := github.GraphQL(ctx, token, detailQuery, pull.variables())
	if err != nil {
		return nil, err
	}
	repo := at(data, "repository")
	pr := at(repo, "pullRequest")
	if pr == nil {
		return nil, githubError(NotFound)
	}
	draft, _ := asBool(at(pr, "isDraft"))
	merged, _ := asBool(at(pr, "merged"))
	state := pullState(strOr(at(pr, "state"), "OPEN"), draft, merged)
	open := state == "open" || state == "draft"
	methods := []string{}
	for _, method := range [][2]string{{"merge", "mergeCommitAllowed"}, {"squash", "squashMergeAllowed"},
		{"rebase", "rebaseMergeAllowed"}} {
		if allowed, _ := asBool(at(repo, method[1])); allowed {
			methods = append(methods, method[0])
		}
	}
	permission := strOr(at(repo, "viewerPermission"), "READ")
	canWrite := permission == "WRITE" || permission == "MAINTAIN" || permission == "ADMIN"
	locked, _ := asBool(at(pr, "locked"))
	author := actor(at(pr, "author"))
	viewerLogin, viewerOK := asStr(at(data, "viewer", "login"))
	isAuthor := viewerOK && viewerLogin == author.Login
	mergeable := "unknown"
	switch strOr(at(pr, "mergeable"), "UNKNOWN") {
	case "MERGEABLE":
		mergeable = "mergeable"
	case "CONFLICTING":
		mergeable = "conflicting"
	}
	var blocked *string
	if open {
		blocked = blockedReason(strOr(at(pr, "mergeStateStatus"), ""), draft)
	}
	var defaultMethod *string
	if method, ok := asStr(at(repo, "viewerDefaultMergeMethod")); ok {
		lower := asciiLower(method)
		defaultMethod = &lower
	}
	return &PullDetail{
		Repository:   pull.Repository(),
		Number:       integer(at(pr, "number")),
		NodeID:       text(at(pr, "id")),
		Title:        text(at(pr, "title")),
		Body:         text(at(pr, "body")),
		State:        state,
		Author:       author,
		BaseRef:      text(at(pr, "baseRefName")),
		HeadRef:      text(at(pr, "headRefName")),
		BaseSHA:      text(at(pr, "baseRefOid")),
		HeadSHA:      text(at(pr, "headRefOid")),
		Additions:    integer(at(pr, "additions")),
		Deletions:    integer(at(pr, "deletions")),
		ChangedFiles: integer(at(pr, "changedFiles")),
		HTMLURL:      text(at(pr, "url")),
		Checks:       checks(at(pr, "commits", "nodes", 0, "commit", "statusCheckRollup")),
		Merge: MergeInfo{
			Methods:       methods,
			Mergeable:     mergeable,
			BlockedReason: blocked,
			DefaultMethod: defaultMethod,
		},
		Viewer: PullViewer{
			Login:      text(at(data, "viewer", "login")),
			CanComment: !locked || canWrite,
			CanReview:  (!locked || canWrite) && !isAuthor && open,
			CanMerge:   canWrite && open,
			IsAuthor:   isAuthor,
		},
		Tasks: []PullTaskRef{},
	}, nil
}

const filesQuery = `query PullFiles($owner: String!, $repo: String!, $number: Int!, $after: String) {
  repository(owner: $owner, name: $repo) { pullRequest(number: $number) {
    files(first: 100, after: $after) { nodes { path viewerViewedState } pageInfo { hasNextPage endCursor } }
  } }
}`

// Files is pulls::files.
func Files(ctx context.Context, github *Client, token string, pull PullRef) ([]PullFile, error) {
	viewed := map[string]bool{}
	var after any
	for range maxFilePages {
		variables := pull.variables()
		variables["after"] = after
		data, err := github.GraphQL(ctx, token, filesQuery, variables)
		if err != nil {
			return nil, err
		}
		files := at(data, "repository", "pullRequest", "files")
		for _, node := range list(at(files, "nodes")) {
			if equalsStr(at(node, "viewerViewedState"), "VIEWED") {
				viewed[text(at(node, "path"))] = true
			}
		}
		if !isTrue(at(files, "pageInfo", "hasNextPage")) {
			break
		}
		after = at(files, "pageInfo", "endCursor")
	}
	result := []PullFile{}
	for page := 1; page <= maxFilePages; page++ {
		reply, err := github.Rest(ctx, token, http.MethodGet, pull.rest("/files?per_page=100&page="+strconv.Itoa(page)), nil)
		if err != nil {
			return nil, err
		}
		files, ok := reply.([]any)
		if !ok {
			return nil, githubError(Network)
		}
		for _, file := range files {
			path := text(at(file, "filename"))
			result = append(result, PullFile{
				Viewed:       viewed[path],
				Path:         path,
				PreviousPath: optStr(at(file, "previous_filename")),
				Status:       text(at(file, "status")),
				Additions:    integer(at(file, "additions")),
				Deletions:    integer(at(file, "deletions")),
				Patch:        optStr(at(file, "patch")),
			})
		}
		if len(files) < 100 {
			break
		}
	}
	return result, nil
}

// Contents is pulls::contents: a file at a commit, as text. A binary or too large file is not a GitHub error: its
// text is null.
func Contents(ctx context.Context, github *Client, token string, pull PullRef, path, sha string) (*FileContents, error) {
	segments := strings.Split(path, "/")
	for i, segment := range segments {
		segments[i] = pathSegment(segment)
	}
	reply, err := github.Rest(ctx, token, http.MethodGet,
		"repos/"+pull.Owner+"/"+pull.Repo+"/contents/"+strings.Join(segments, "/")+"?ref="+sha, nil)
	if err != nil {
		return nil, err
	}
	size, ok := asU64(at(reply, "size"))
	if !ok {
		size = ^uint64(0)
	}
	if !equalsStr(at(reply, "type"), "file") || !equalsStr(at(reply, "encoding"), "base64") || size > maxContentBytes {
		return &FileContents{}, nil
	}
	raw := strings.Join(strings.Fields(text(at(reply, "content"))), "")
	decoded, err := base64.StdEncoding.Strict().DecodeString(raw)
	if err != nil {
		decoded = nil
	}
	// A NUL byte marks a binary file, as git does.
	if !utf8.Valid(decoded) || strings.Contains(string(decoded), "\x00") {
		return &FileContents{}, nil
	}
	contents := string(decoded)
	return &FileContents{Text: &contents}, nil
}

// The fields of a review comment and of a review thread, for every query and mutation that returns them.
const (
	commentFields = "id databaseId body createdAt state viewerCanUpdate author { login avatarUrl }"
	threadFields  = "id path line startLine diffSide startDiffSide isResolved isOutdated viewerCanResolve viewerCanReply " +
		"comments(first: 100) { nodes { " + commentFields + " } }"
)

const threadsQuery = "query PullThreads($owner: String!, $repo: String!, $number: Int!, $after: String) {\n" +
	"  repository(owner: $owner, name: $repo) { pullRequest(number: $number) {\n" +
	"    reviewThreads(first: 100, after: $after) { nodes { " + threadFields + " } pageInfo { hasNextPage endCursor } }\n" +
	"  } }\n}"

// Threads is pulls::threads.
func Threads(ctx context.Context, github *Client, token string, pull PullRef) ([]ReviewThread, error) {
	threads := []ReviewThread{}
	var after any
	for range maxFilePages {
		variables := pull.variables()
		variables["after"] = after
		data, err := github.GraphQL(ctx, token, threadsQuery, variables)
		if err != nil {
			return nil, err
		}
		page := at(data, "repository", "pullRequest", "reviewThreads")
		for _, node := range list(at(page, "nodes")) {
			threads = append(threads, reviewThread(node))
		}
		if !isTrue(at(page, "pageInfo", "hasNextPage")) {
			break
		}
		after = at(page, "pageInfo", "endCursor")
	}
	return threads, nil
}

// reviewThread is one GraphQL PullRequestReviewThread (see threadFields).
func reviewThread(node any) ReviewThread {
	isResolved, _ := asBool(at(node, "isResolved"))
	isOutdated, _ := asBool(at(node, "isOutdated"))
	canResolve, _ := asBool(at(node, "viewerCanResolve"))
	canReply, _ := asBool(at(node, "viewerCanReply"))
	comments := []ReviewComment{}
	for _, comment := range list(at(node, "comments", "nodes")) {
		comments = append(comments, reviewComment(comment))
	}
	return ReviewThread{
		ID:         text(at(node, "id")),
		Path:       text(at(node, "path")),
		Side:       strOr(at(node, "diffSide"), "RIGHT"),
		Line:       optI64(at(node, "line")),
		StartLine:  optI64(at(node, "startLine")),
		StartSide:  optStr(at(node, "startDiffSide")),
		IsResolved: isResolved,
		IsOutdated: isOutdated,
		CanResolve: canResolve,
		CanReply:   canReply,
		Comments:   comments,
	}
}

// reviewComment is one GraphQL PullRequestReviewComment.
func reviewComment(node any) ReviewComment {
	canEdit, _ := asBool(at(node, "viewerCanUpdate"))
	return ReviewComment{
		ID:         text(at(node, "id")),
		DatabaseID: integer(at(node, "databaseId")),
		Author:     actor(at(node, "author")),
		Body:       text(at(node, "body")),
		CreatedAt:  millis(at(node, "createdAt")),
		Pending:    equalsStr(at(node, "state"), "PENDING"),
		CanEdit:    canEdit,
	}
}

const conversationQuery = `query PullConversation($owner: String!, $repo: String!, $number: Int!) {
  repository(owner: $owner, name: $repo) { pullRequest(number: $number) {
    comments(last: 100) { nodes { body createdAt author { login avatarUrl } } }
    reviews(last: 100, states: [APPROVED, CHANGES_REQUESTED, COMMENTED]) { nodes { body state submittedAt author { login avatarUrl } } }
  } }
}`

// Conversation is pulls::conversation.
func Conversation(ctx context.Context, github *Client, token string, pull PullRef) ([]PullTimelineItem, error) {
	data, err := github.GraphQL(ctx, token, conversationQuery, pull.variables())
	if err != nil {
		return nil, err
	}
	pr := at(data, "repository", "pullRequest")
	items := []PullTimelineItem{}
	for _, node := range list(at(pr, "comments", "nodes")) {
		items = append(items, PullTimelineItem{Kind: "comment", Author: actor(at(node, "author")),
			Body: text(at(node, "body")), CreatedAt: millis(at(node, "createdAt"))})
	}
	for _, node := range list(at(pr, "reviews", "nodes")) {
		// A review with inline comments only and no summary adds nothing to the conversation.
		if equalsStr(at(node, "state"), "COMMENTED") && strings.TrimSpace(text(at(node, "body"))) == "" {
			continue
		}
		var state *string
		if s, ok := asStr(at(node, "state")); ok {
			lower := asciiLower(s)
			state = &lower
		}
		items = append(items, PullTimelineItem{Kind: "review", Author: actor(at(node, "author")),
			Body: text(at(node, "body")), CreatedAt: millis(at(node, "submittedAt")), ReviewState: state})
	}
	sort.SliceStable(items, func(i, j int) bool { return items[i].CreatedAt < items[j].CreatedAt })
	return items, nil
}

const pullIDQuery = `query PullId($owner: String!, $repo: String!, $number: Int!) {
  repository(owner: $owner, name: $repo) { pullRequest(number: $number) { id } }
}`

// nodeID is GitHub's node id of the pull request.
func nodeID(ctx context.Context, github *Client, token string, pull PullRef) (string, error) {
	data, err := github.GraphQL(ctx, token, pullIDQuery, pull.variables())
	if err != nil {
		return "", err
	}
	id, ok := asStr(at(data, "repository", "pullRequest", "id"))
	if !ok {
		return "", githubError(NotFound)
	}
	return id, nil
}

// SetViewed is pulls::set_viewed.
func SetViewed(ctx context.Context, github *Client, token string, pull PullRef, path string, viewed bool) error {
	id, err := nodeID(ctx, github, token, pull)
	if err != nil {
		return err
	}
	query := "mutation UnmarkViewed($pullId: ID!, $path: String!) { unmarkFileAsViewed(input: { pullRequestId: $pullId, path: $path }) { clientMutationId } }"
	if viewed {
		query = "mutation MarkViewed($pullId: ID!, $path: String!) { markFileAsViewed(input: { pullRequestId: $pullId, path: $path }) { clientMutationId } }"
	}
	_, err = github.GraphQL(ctx, token, query, map[string]any{"pullId": id, "path": path})
	return err
}

// MergeBase is GithubMergeBase.
type MergeBase struct {
	// The commit GitHub diffs the pull request against (the old side of every file).
	SHA string `json:"sha"`
}

// GetMergeBase is pulls::merge_base: the old side of the pull request's diff (the base branch may have moved on
// since).
func GetMergeBase(ctx context.Context, github *Client, token string, pull PullRef) (*MergeBase, error) {
	detail, err := Detail(ctx, github, token, pull)
	if err != nil {
		return nil, err
	}
	if detail.BaseSHA == "" || !AllAlnum(detail.BaseSHA) || detail.HeadSHA == "" || !AllAlnum(detail.HeadSHA) {
		return nil, githubError(NotFound)
	}
	reply, err := github.Rest(ctx, token, http.MethodGet, "repos/"+pull.Owner+"/"+pull.Repo+"/compare/"+
		detail.BaseSHA+"..."+detail.HeadSHA+"?per_page=1", nil)
	if err != nil {
		return nil, err
	}
	sha := text(at(reply, "merge_base_commit", "sha"))
	if sha == "" {
		return nil, githubError(NotFound)
	}
	return &MergeBase{SHA: sha}, nil
}
