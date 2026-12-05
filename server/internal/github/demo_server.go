package github

// Development only: a local stand-in for GitHub with sample pull requests, so the PR review screens show data with
// no real GitHub App. It keeps changes (comments, reviews, merges) in memory until the server stops.
// The answers must stay byte for byte the same as in Orbit 0.5.1.

import (
	"bytes"
	"crypto/sha256"
	"encoding/base64"
	"encoding/hex"
	"encoding/json"
	"fmt"
	"io"
	"net"
	"net/http"
	"net/url"
	"slices"
	"strconv"
	"strings"
	"sync"
	"time"
	"unicode/utf8"
)

const (
	demoRepositoryName = "acme/orbit"
	demoDeveloperLogin = "orbit-dev"
	demoMemberLogin    = "mia-chen"
	demoBodyLimit      = 4 * 1024 * 1024
)

// StartDemoGithub starts the demo GitHub on a free local port and returns its base URL.
func StartDemoGithub() (*url.URL, error) {
	listener, err := net.Listen("tcp", "127.0.0.1:0")
	if err != nil {
		return nil, fmt.Errorf("bind a local port: %w", err)
	}
	base, err := url.Parse(fmt.Sprintf("http://%s/", listener.Addr()))
	if err != nil {
		listener.Close()
		return nil, err
	}
	demo := demoSample()
	go func() { _ = http.Serve(listener, demo) }()
	return base, nil
}

// ---- the sample data ----

const demoPull482Title = "Rate-limit GitHub webhook deliveries per installation"

// demoMarked is one line of a marked file: '+' added, '-' removed, ' ' on both sides.
type demoMarked struct {
	kind rune
	text string
}

type demoFile struct {
	path         string
	previousPath *string
	status       string
	old, new     *string
	patch        *string
	additions    int64
	deletions    int64
}

// demoLines splits text into lines: no empty last line, a trailing "\r" dropped.
func demoLines(text string) []string {
	if text == "" {
		return nil
	}
	lines := strings.Split(strings.TrimSuffix(text, "\n"), "\n")
	for i, line := range lines {
		lines[i] = strings.TrimSuffix(line, "\r")
	}
	return lines
}

// demoChanged builds a file from marked lines.
func demoChanged(path, marked string) demoFile {
	var lines []demoMarked
	for _, line := range demoLines(marked) {
		kind, size := ' ', 0
		if line != "" {
			kind, size = utf8.DecodeRuneInString(line)
		}
		lines = append(lines, demoMarked{kind, line[size:]})
	}
	side := func(keep rune) *string {
		var text []string
		for _, line := range lines {
			if line.kind == ' ' || line.kind == keep {
				text = append(text, line.text)
			}
		}
		if len(text) == 0 {
			return nil
		}
		joined := strings.Join(text, "\n") + "\n"
		return &joined
	}
	file := demoFile{path: path, old: side('-'), new: side('+'), status: "modified"}
	switch {
	case file.old == nil:
		file.status = "added"
	case file.new == nil:
		file.status = "removed"
	}
	for _, line := range lines {
		switch line.kind {
		case '+':
			file.additions++
		case '-':
			file.deletions++
		}
	}
	patch := demoPatch(lines)
	file.patch = &patch
	return file
}

func (file demoFile) renamed(from string) demoFile {
	file.previousPath = &from
	file.status = "renamed"
	return file
}

// demoLarge is a file GitHub sends no patch for (too large).
func demoLarge(path string, additions, deletions int64) demoFile {
	return demoFile{path: path, status: "modified", additions: additions, deletions: deletions}
}

// lineOf is the new-file line that contains needle (1-based), 1 when none does.
func (file demoFile) lineOf(needle string) int64 {
	if file.new == nil {
		return 1
	}
	for index, line := range demoLines(*file.new) {
		if strings.Contains(line, needle) {
			return int64(index) + 1
		}
	}
	return 1
}

// demoPatch is a unified diff (GitHub's `patch`): hunks with three lines of context.
func demoPatch(lines []demoMarked) string {
	const context = 3
	type group struct{ start, end int }
	var groups []group
	for index, line := range lines {
		if line.kind == ' ' {
			continue
		}
		start, end := max(index-context, 0), min(index+1+context, len(lines))
		if last := len(groups) - 1; last >= 0 && start <= groups[last].end {
			groups[last].end = max(groups[last].end, end)
		} else {
			groups = append(groups, group{start, end})
		}
	}
	count := func(lines []demoMarked, other rune) int {
		n := 0
		for _, line := range lines {
			if line.kind != other {
				n++
			}
		}
		return n
	}
	first := func(before, count int) int {
		if count == 0 {
			return before
		}
		return before + 1
	}
	var out []string
	for _, g := range groups {
		before, hunk := lines[:g.start], lines[g.start:g.end]
		oldBefore, newBefore := count(before, '+'), count(before, '-')
		oldCount, newCount := count(hunk, '+'), count(hunk, '-')
		out = append(out, fmt.Sprintf("@@ -%d,%d +%d,%d @@", first(oldBefore, oldCount), oldCount, first(newBefore, newCount), newCount))
		for _, line := range hunk {
			out = append(out, string(line.kind)+line.text)
		}
	}
	return strings.Join(out, "\n")
}

type demoCheck struct {
	name, status string
	conclusion   *string
}

type demoPull struct {
	number                               int64
	title, body, author                  string
	closed, draft, merged                bool
	headRef, baseSHA, headSHA, mergeBase string
	files                                []demoFile
	updated                              int64
	checks                               []demoCheck
	mergeState                           string
	requested                            []string
}

type demoComment struct {
	id           int64
	author, body string
	created      int64
	// The review the comment belongs to; a pending review hides it from everyone but its author.
	review *int64
}

type demoThread struct {
	id, number int64
	path, side string
	line       int64
	startLine  *int64
	startSide  *string
	resolved   bool
	comments   []demoComment
}

type demoReview struct {
	id, number int64
	author     string
	// PENDING, APPROVED, CHANGES_REQUESTED or COMMENTED.
	state, body string
	submitted   int64
}

// demoConversationComment is a comment on the pull request itself.
type demoConversationComment struct {
	pull         int64
	author, body string
	created      int64
}

type demoViewedKey struct {
	login string
	pull  int64
	path  string
}

type demoAccount struct {
	id    int64
	login string
}

type demoState struct {
	mu       sync.Mutex
	pulls    []*demoPull
	threads  []*demoThread
	reviews  []*demoReview
	comments []demoConversationComment
	viewed   map[demoViewedKey]bool
	// Access token → account.
	tokens map[string]demoAccount
	nextID int64
}

func demoSHA(seed string) string {
	sum := sha256.Sum256([]byte(seed))
	return hex.EncodeToString(sum[:20])
}

func demoNowSecs() int64 { return time.Now().UnixMilli() / 1000 }

// demoISO formats like jiff's Timestamp: RFC 3339 in UTC, no fraction for whole seconds.
func demoISO(secs int64) string { return time.Unix(secs, 0).UTC().Format("2006-01-02T15:04:05Z") }

func demoAvatar(login string) string {
	colors := [...]string{"#e5484d", "#3e63dd", "#30a46c", "#f76b15", "#8e4ec6", "#12a594"}
	sum := 0
	for i := 0; i < len(login); i++ {
		sum += int(login[i])
	}
	letter := '?'
	if login != "" {
		letter, _ = utf8.DecodeRuneInString(login)
	}
	if 'a' <= letter && letter <= 'z' {
		letter -= 'a' - 'A'
	}
	svg := fmt.Sprintf("<svg xmlns='http://www.w3.org/2000/svg' width='64' height='64'><rect width='64' height='64' fill='%s'/>"+
		"<text x='32' y='42' font-family='sans-serif' font-size='30' fill='white' text-anchor='middle'>%c</text></svg>",
		colors[sum%len(colors)], letter)
	return "data:image/svg+xml;base64," + base64.StdEncoding.EncodeToString([]byte(svg))
}

func demoAuthor(login string) map[string]any {
	return map[string]any{"login": login, "avatarUrl": demoAvatar(login)}
}

func demoPtr[T any](value T) *T { return &value }

// demoNullable is the JSON value of an optional field: null when absent.
func demoNullable[T any](value *T) any {
	if value == nil {
		return nil
	}
	return *value
}

// The sample files, as marked lines: '+' added, '-' removed, ' ' on both sides.

const demoLimitRS = "" +
	"+//! A token bucket for each GitHub App installation, so one noisy repository cannot flood the webhook queue.\n" +
	"+\n" +
	"+use std::collections::HashMap;\n" +
	"+use std::time::{Duration, Instant};\n" +
	"+\n" +
	"+/// Deliveries an installation may send in a burst.\n" +
	"+const BURST: u32 = 60;\n" +
	"+/// How fast the bucket fills again.\n" +
	"+const REFILL_EVERY: Duration = Duration::from_secs(1);\n" +
	"+\n" +
	"+pub struct DeliveryLimiter {\n" +
	"+    buckets: HashMap<i64, Bucket>,\n" +
	"+}\n" +
	"+\n" +
	"+struct Bucket {\n" +
	"+    tokens: u32,\n" +
	"+    filled_at: Instant,\n" +
	"+}\n" +
	"+\n" +
	"+impl DeliveryLimiter {\n" +
	"+    pub fn new() -> Self {\n" +
	"+        Self { buckets: HashMap::new() }\n" +
	"+    }\n" +
	"+\n" +
	"+    /// `true` when the delivery may go on; `false` when GitHub should retry it later.\n" +
	"+    pub fn allow(&mut self, installation: i64, now: Instant) -> bool {\n" +
	"+        let bucket = self.buckets.entry(installation).or_insert(Bucket { tokens: BURST, filled_at: now });\n" +
	"+        let refills = now.duration_since(bucket.filled_at).as_secs() as u32;\n" +
	"+        if refills > 0 {\n" +
	"+            bucket.tokens = (bucket.tokens + refills).min(BURST);\n" +
	"+            bucket.filled_at = now;\n" +
	"+        }\n" +
	"+        if bucket.tokens == 0 {\n" +
	"+            return false;\n" +
	"+        }\n" +
	"+        bucket.tokens -= 1;\n" +
	"+        true\n" +
	"+    }\n" +
	"+}\n"

const demoModRS = "" +
	" //! GitHub webhooks: verify, then hand each delivery to the queue.\n" +
	"\n" +
	"+mod limit;\n" +
	"+\n" +
	" use axum::http::StatusCode;\n" +
	"+use std::sync::Mutex;\n" +
	"+use std::time::Instant;\n" +
	"\n" +
	" use crate::queue::DeliveryQueue;\n" +
	"+use limit::DeliveryLimiter;\n" +
	"\n" +
	" pub struct WebhookState {\n" +
	"     pub queue: DeliveryQueue,\n" +
	"     pub secret: Vec<u8>,\n" +
	"+    pub limiter: Mutex<DeliveryLimiter>,\n" +
	" }\n" +
	"\n" +
	" pub async fn receive(state: &WebhookState, installation: i64, body: &[u8], signature: &str) -> StatusCode {\n" +
	"     if !verify(&state.secret, body, signature) {\n" +
	"         return StatusCode::UNAUTHORIZED;\n" +
	"     }\n" +
	"-    state.queue.push(installation, body.to_vec()).await;\n" +
	"-    StatusCode::ACCEPTED\n" +
	"+    let allowed = state.limiter.lock().expect(\"limiter lock\").allow(installation, Instant::now());\n" +
	"+    if !allowed {\n" +
	"+        // GitHub retries a delivery that gets 429, with backoff.\n" +
	"+        return StatusCode::TOO_MANY_REQUESTS;\n" +
	"+    }\n" +
	"+    state.queue.push(installation, body.to_vec()).await;\n" +
	"+    StatusCode::ACCEPTED\n" +
	" }\n" +
	"\n" +
	" fn verify(secret: &[u8], body: &[u8], signature: &str) -> bool {\n" +
	"     let expected = hmac_sha256(secret, body);\n" +
	"     constant_time_eq(expected.as_bytes(), signature.trim_start_matches(\"sha256=\").as_bytes())\n" +
	" }\n"

const demoTestRS = "" +
	"+use std::time::{Duration, Instant};\n" +
	"+\n" +
	"+use orbit_server::github::limit::DeliveryLimiter;\n" +
	"+\n" +
	"+#[test]\n" +
	"+fn a_burst_is_allowed_then_refused() {\n" +
	"+    let mut limiter = DeliveryLimiter::new();\n" +
	"+    let now = Instant::now();\n" +
	"+    assert!((0..60).all(|_| limiter.allow(7, now)));\n" +
	"+    assert!(!limiter.allow(7, now));\n" +
	"+}\n" +
	"+\n" +
	"+#[test]\n" +
	"+fn the_bucket_fills_again() {\n" +
	"+    let mut limiter = DeliveryLimiter::new();\n" +
	"+    let now = Instant::now();\n" +
	"+    (0..60).for_each(|_| { limiter.allow(7, now); });\n" +
	"+    assert!(limiter.allow(7, now + Duration::from_secs(2)));\n" +
	"+}\n" +
	"+\n" +
	"+#[test]\n" +
	"+fn installations_have_their_own_buckets() {\n" +
	"+    let mut limiter = DeliveryLimiter::new();\n" +
	"+    let now = Instant::now();\n" +
	"+    (0..60).for_each(|_| { limiter.allow(7, now); });\n" +
	"+    assert!(limiter.allow(8, now));\n" +
	"+}\n"

const demoWebhooksTSX = "" +
	" import { Badge } from '@/components/ui/badge'\n" +
	" import { SettingsCard } from '@/components/settings/SettingsCard'\n" +
	"\n" +
	" export function WebhooksPage({ deliveries }: { deliveries: Delivery[] }) {\n" +
	"   return (\n" +
	"     <SettingsCard title=\"Recent deliveries\">\n" +
	"       {deliveries.map((delivery) => (\n" +
	"         <div key={delivery.id} className=\"flex items-center gap-2\">\n" +
	"           <span className=\"font-mono text-xs\">{delivery.event}</span>\n" +
	"-          <Badge>{delivery.status}</Badge>\n" +
	"+          <Badge variant={delivery.status === 429 ? 'warning' : 'secondary'}>\n" +
	"+            {delivery.status === 429 ? 'Retried later' : delivery.status}\n" +
	"+          </Badge>\n" +
	"         </div>\n" +
	"       ))}\n" +
	"     </SettingsCard>\n" +
	"   )\n" +
	" }\n"

const demoDocsMD = "" +
	" # GitHub webhooks\n" +
	"\n" +
	" Orbit receives pull request, review and check events from your GitHub App.\n" +
	"\n" +
	"-Every delivery is queued at once.\n" +
	"+Every installation may send 60 deliveries in a burst, then one each second.\n" +
	"+A delivery over the limit gets `429 Too Many Requests`, and GitHub sends it again later.\n" +
	"\n" +
	" ## Troubleshooting\n" +
	"\n" +
	" Open **Settings → Webhooks** to see the recent deliveries.\n"

const demoShortcutsTSX = "" +
	" export const pullShortcuts = [\n" +
	"   { key: 'j', label: 'Next file' },\n" +
	"   { key: 'k', label: 'Previous file' },\n" +
	"+  { key: 'n', label: 'Next comment' },\n" +
	"+  { key: 'p', label: 'Previous comment' },\n" +
	"+  { key: 'v', label: 'Mark file as viewed' },\n" +
	" ]\n"

const demoQueueRS = "" +
	" pub struct DeliveryQueue {\n" +
	"-    capacity: usize,\n" +
	"+    /// Deliveries past this wait in the database instead of in memory.\n" +
	"+    capacity: usize,\n" +
	"+    spilled: u64,\n" +
	" }\n"

const demoRetryRS = "" +
	" pub fn retry_after(attempt: u32) -> Duration {\n" +
	"-    Duration::from_secs(5)\n" +
	"+    // 5 s, 10 s, 20 s … at most 5 minutes\n" +
	"+    Duration::from_secs(5 * 2u64.pow(attempt.min(6))).min(Duration::from_secs(300))\n" +
	" }\n"

func demoSample() *demoState {
	now := demoNowSecs()
	success, failure := demoPtr("SUCCESS"), demoPtr("FAILURE")
	pulls := []*demoPull{
		{
			number: 482,
			title:  demoPull482Title,
			body: "A busy repository can send hundreds of deliveries in a minute (a rebase of a long branch, a CI " +
				"matrix). Today they all go into the queue at once and other workspaces wait.\n\n" +
				"## What changes\n\n- A token bucket for each installation: a burst of **60**, then 1 each second.\n" +
				"- Over the limit, Orbit answers `429`; GitHub retries the delivery with backoff.\n" +
				"- Settings → Webhooks shows these deliveries as *Retried later*.\n\n" +
				"## How to test\n\n1. `cargo test -p orbit-server --test github_limit`\n2. Send 100 test deliveries " +
				"from the GitHub App settings and look at the deliveries list.",
			author:    demoMemberLogin,
			headRef:   "mia/webhook-rate-limit",
			baseSHA:   demoSHA("482-base"),
			headSHA:   demoSHA("482-head"),
			mergeBase: demoSHA("482-merge-base"),
			files: []demoFile{
				demoChanged("apps/server/src/github/limit.rs", demoLimitRS),
				demoChanged("apps/server/src/github/mod.rs", demoModRS),
				demoChanged("apps/server/tests/github_limit.rs", demoTestRS),
				demoChanged("apps/web/src/features/settings/WebhooksPage.tsx", demoWebhooksTSX),
				demoChanged("docs/github-webhooks.md", demoDocsMD).renamed("docs/webhooks.md"),
				demoLarge("bun.lock", 412, 388),
			},
			updated: now - 25*60,
			checks: []demoCheck{
				{"server / test", "COMPLETED", success},
				{"server / clippy", "COMPLETED", success},
				{"web / typecheck", "COMPLETED", success},
				{"e2e", "COMPLETED", success},
			},
			mergeState: "CLEAN",
			requested:  []string{demoDeveloperLogin},
		},
		{
			number:     479,
			title:      "Keyboard shortcuts for review comments",
			body:       "Still a draft: `n` and `p` jump between comments, `v` marks a file as viewed.",
			author:     "sam-lee",
			draft:      true,
			headRef:    "sam/review-shortcuts",
			baseSHA:    demoSHA("479-base"),
			headSHA:    demoSHA("479-head"),
			mergeBase:  demoSHA("479-merge-base"),
			files:      []demoFile{demoChanged("apps/web/src/features/pulls/shortcuts.ts", demoShortcutsTSX)},
			updated:    now - 3*3600,
			checks:     []demoCheck{{"web / typecheck", "IN_PROGRESS", nil}, {"e2e", "QUEUED", nil}},
			mergeState: "DRAFT",
		},
		{
			number:     477,
			title:      "Spill the delivery queue to the database when it is full",
			body:       "Keeps memory flat when GitHub sends a lot at once.",
			author:     demoDeveloperLogin,
			headRef:    "dev/queue-spill",
			baseSHA:    demoSHA("477-base"),
			headSHA:    demoSHA("477-head"),
			mergeBase:  demoSHA("477-merge-base"),
			files:      []demoFile{demoChanged("apps/server/src/queue.rs", demoQueueRS)},
			updated:    now - 90*60,
			checks:     []demoCheck{{"server / test", "COMPLETED", failure}, {"server / clippy", "COMPLETED", success}},
			mergeState: "BEHIND",
			requested:  []string{demoMemberLogin},
		},
		{
			number:     470,
			title:      "Exponential backoff for webhook retries",
			body:       "Retries wait 5 s, 10 s, 20 s and so on, at most 5 minutes.",
			author:     demoDeveloperLogin,
			closed:     true,
			merged:     true,
			headRef:    "dev/retry-backoff",
			baseSHA:    demoSHA("470-base"),
			headSHA:    demoSHA("470-head"),
			mergeBase:  demoSHA("470-merge-base"),
			files:      []demoFile{demoChanged("apps/server/src/retry.rs", demoRetryRS)},
			updated:    now - 26*3600,
			checks:     []demoCheck{{"server / test", "COMPLETED", success}},
			mergeState: "CLEAN",
		},
		{
			number:     466,
			title:      "Try a Redis queue for deliveries",
			body:       "Closed: the database queue is enough for now.",
			author:     "sam-lee",
			closed:     true,
			headRef:    "sam/redis-queue",
			baseSHA:    demoSHA("466-base"),
			headSHA:    demoSHA("466-head"),
			mergeBase:  demoSHA("466-merge-base"),
			files:      []demoFile{demoChanged("apps/server/src/retry.rs", demoRetryRS)},
			updated:    now - 4*86_400,
			mergeState: "CLEAN",
		},
	}
	slices.SortStableFunc(pulls, func(a, b *demoPull) int { return int(b.updated - a.updated) })
	demo := &demoState{
		pulls:  pulls,
		viewed: map[demoViewedKey]bool{},
		tokens: map[string]demoAccount{
			"demo-dev": {1001, demoDeveloperLogin},
			"demo-mia": {1002, demoMemberLogin},
		},
		nextID: 10_000,
	}
	featured := demo.pull(482)
	limit, module := featured.files[0], featured.files[1]
	demo.threads = []*demoThread{
		{
			id: 1, number: 482, path: limit.path, side: "RIGHT", line: limit.lineOf("as_secs() as u32"),
			comments: []demoComment{
				{9001, "sam-lee", "This drops the part of a second that is left: after 1.9 s only one token comes back. Is that on purpose?", now - 50*60, demoPtr[int64](1)},
				{9002, demoMemberLogin, "Yes: a little slower than the limit is fine here, and it keeps the math in whole seconds.", now - 40*60, demoPtr[int64](2)},
			},
		},
		{
			id: 2, number: 482, path: module.path, side: "RIGHT", line: module.lineOf(`expect("limiter lock")`), resolved: true,
			comments: []demoComment{
				{9003, "sam-lee", "A `std::sync::Mutex` in an async handler is OK while the lock is not held across an `.await` — and it is not. 👍", now - 48*60, demoPtr[int64](1)},
			},
		},
	}
	demo.reviews = []*demoReview{
		{1, 482, "sam-lee", "COMMENTED", "Looks good overall, one question on the refill.", now - 48*60},
		{2, 482, demoMemberLogin, "COMMENTED", "", now - 40*60},
		{3, 477, demoMemberLogin, "APPROVED", "Nice and small. The failing test is the flaky one from #461.", now - 90*60},
		{4, 470, demoMemberLogin, "APPROVED", "", now - 27*3600},
	}
	demo.comments = []demoConversationComment{
		{482, demoMemberLogin, "This is the first part of the webhook work. The queue spill comes in #477.", now - 55*60},
		{482, "sam-lee", "Tried it with 300 deliveries from the App settings: 60 went through, the rest came back over the next 4 minutes.", now - 35*60},
	}
	return demo
}

func (demo *demoState) id() int64 {
	demo.nextID++
	return demo.nextID
}

func (demo *demoState) pull(number int64) *demoPull {
	for _, pull := range demo.pulls {
		if pull.number == number {
			return pull
		}
	}
	return nil
}

func (demo *demoState) pending(review *int64) bool {
	if review == nil {
		return false
	}
	return slices.ContainsFunc(demo.reviews, func(item *demoReview) bool { return item.id == *review && item.state == "PENDING" })
}

func (demo *demoState) commentJSON(comment demoComment, viewer string) map[string]any {
	state := "SUBMITTED"
	if demo.pending(comment.review) {
		state = "PENDING"
	}
	return map[string]any{
		"id": fmt.Sprintf("PRRC_demo_%d", comment.id), "databaseId": comment.id, "body": comment.body,
		"createdAt": demoISO(comment.created), "state": state,
		"viewerCanUpdate": comment.author == viewer, "author": demoAuthor(comment.author),
	}
}

// threadJSON is a thread as viewer sees it: others' pending comments are hidden. nil when nothing is left.
func (demo *demoState) threadJSON(thread *demoThread, viewer string) any {
	comments := []any{}
	for _, comment := range thread.comments {
		if comment.author == viewer || !demo.pending(comment.review) {
			comments = append(comments, demo.commentJSON(comment, viewer))
		}
	}
	if len(comments) == 0 {
		return nil
	}
	return map[string]any{
		"id": fmt.Sprintf("PRRT_demo_%d", thread.id), "path": thread.path, "line": thread.line,
		"startLine": demoNullable(thread.startLine), "diffSide": thread.side, "startDiffSide": demoNullable(thread.startSide),
		"isResolved": thread.resolved, "isOutdated": false, "viewerCanResolve": true, "viewerCanReply": true,
		"comments": map[string]any{"nodes": comments},
	}
}

func demoRollup(pull *demoPull) any {
	if len(pull.checks) == 0 {
		return nil
	}
	nodes := []any{}
	failed, running := false, false
	for _, check := range pull.checks {
		nodes = append(nodes, map[string]any{
			"__typename": "CheckRun", "name": check.name, "status": check.status, "conclusion": demoNullable(check.conclusion),
			"detailsUrl": "https://github.com/" + demoRepositoryName + "/actions",
		})
		failed = failed || (check.conclusion != nil && *check.conclusion == "FAILURE")
		running = running || check.status != "COMPLETED"
	}
	state := "SUCCESS"
	if failed {
		state = "FAILURE"
	} else if running {
		state = "PENDING"
	}
	return map[string]any{"state": state, "contexts": map[string]any{"nodes": nodes}}
}

func demoDetail(pull *demoPull) map[string]any {
	state := "OPEN"
	if pull.merged {
		state = "MERGED"
	} else if pull.closed {
		state = "CLOSED"
	}
	mergeable := "MERGEABLE"
	if pull.mergeState == "DIRTY" {
		mergeable = "CONFLICTING"
	}
	var additions, deletions int64
	for _, file := range pull.files {
		additions += file.additions
		deletions += file.deletions
	}
	return map[string]any{
		"id": fmt.Sprintf("PR_demo_%d", pull.number), "number": pull.number, "title": pull.title, "body": pull.body,
		"state": state, "isDraft": pull.draft, "merged": pull.merged, "locked": false,
		"url":       fmt.Sprintf("https://github.com/%s/pull/%d", demoRepositoryName, pull.number),
		"additions": additions, "deletions": deletions,
		"changedFiles": len(pull.files), "baseRefName": "main", "headRefName": pull.headRef,
		"baseRefOid": pull.baseSHA, "headRefOid": pull.headSHA,
		"mergeable": mergeable, "mergeStateStatus": pull.mergeState, "author": demoAuthor(pull.author),
		"commits": map[string]any{"nodes": []any{map[string]any{"commit": map[string]any{"statusCheckRollup": demoRollup(pull)}}}},
	}
}

// ---- the HTTP side ----

// demoAnswer is a response: a JSON body (application/json) or none (body nil, no content type).
type demoAnswer struct {
	status   int
	location string
	body     []byte
}

// demoReply encodes JSON: compact, keys sorted, no HTML escaping, no trailing newline.
func demoReply(status int, body any) demoAnswer {
	var buf bytes.Buffer
	encoder := json.NewEncoder(&buf)
	encoder.SetEscapeHTML(false)
	if err := encoder.Encode(body); err != nil {
		return demoAnswer{status: http.StatusInternalServerError}
	}
	return demoAnswer{status: status, body: bytes.TrimSuffix(buf.Bytes(), []byte("\n"))}
}

func demoNotFound() demoAnswer { return demoReply(404, map[string]any{"message": "Not Found"}) }

func demoGraphqlError(kind, message string) demoAnswer {
	return demoReply(200, map[string]any{"errors": []any{map[string]any{"type": kind, "message": message}}})
}

func demoData(value any) demoAnswer { return demoReply(200, map[string]any{"data": value}) }

func (demo *demoState) ServeHTTP(w http.ResponseWriter, r *http.Request) {
	answer := demo.handle(r)
	if answer.location != "" {
		w.Header().Set("Location", answer.location)
	}
	if answer.body != nil {
		w.Header().Set("Content-Type", "application/json")
	}
	w.WriteHeader(answer.status)
	_, _ = w.Write(answer.body)
}

// demoQuery parses a query string like url::form_urlencoded into a map: the last value of a key wins.
func demoQuery(raw string) map[string]string {
	values, _ := url.ParseQuery(raw)
	query := map[string]string{}
	for key, list := range values {
		query[key] = list[len(list)-1]
	}
	return query
}

// demoBody parses the request body into generic JSON: null when it is not JSON.
func demoBody(r *http.Request) any {
	raw, err := io.ReadAll(io.LimitReader(r.Body, demoBodyLimit+1))
	if err != nil || len(raw) > demoBodyLimit || !json.Valid(raw) {
		return nil
	}
	decoder := json.NewDecoder(bytes.NewReader(raw))
	decoder.UseNumber()
	var body any
	if decoder.Decode(&body) != nil {
		return nil
	}
	return body
}

// demoField is value[key]: null unless value is an object with that key.
func demoField(value any, key string) any {
	object, _ := value.(map[string]any)
	return object[key]
}

func demoString(value any) (string, bool) {
	text, ok := value.(string)
	return text, ok
}

// demoInt reads an int64: only a JSON integer that fits.
func demoInt(value any) (int64, bool) {
	number, ok := value.(json.Number)
	if !ok {
		return 0, false
	}
	parsed, err := strconv.ParseInt(string(number), 10, 64)
	return parsed, err == nil
}

func demoStringOr(value any, fallback string) string {
	if text, ok := demoString(value); ok {
		return text
	}
	return fallback
}

func demoIntOr(value any, fallback int64) int64 {
	if number, ok := demoInt(value); ok {
		return number
	}
	return fallback
}

func demoOptionalInt(value any) *int64 {
	if number, ok := demoInt(value); ok {
		return &number
	}
	return nil
}

func demoOptionalString(value any) *string {
	if text, ok := demoString(value); ok {
		return &text
	}
	return nil
}

// demoNode parses a node id such as "PRRT_demo_7".
func demoNode(value any, prefix string) (int64, bool) {
	text, ok := demoString(value)
	if !ok {
		return 0, false
	}
	rest, ok := strings.CutPrefix(text, prefix)
	if !ok {
		return 0, false
	}
	number, err := strconv.ParseInt(rest, 10, 64)
	return number, err == nil
}

func (demo *demoState) handle(r *http.Request) demoAnswer {
	auth, _ := strings.CutPrefix(r.Header.Get("Authorization"), "Bearer ")
	body := demoBody(r)
	query := demoQuery(r.URL.RawQuery)
	demo.mu.Lock()
	defer demo.mu.Unlock()
	path := r.URL.EscapedPath()
	// OAuth, for a member who connects again: any code gives a new demo account.
	if path == "/github/web/login/oauth/authorize" {
		return demoAnswer{status: http.StatusFound, location: fmt.Sprintf("%s?code=demo&state=%s", query["redirect_uri"], query["state"])}
	}
	if path == "/github/web/login/oauth/access_token" {
		id := demo.id()
		token := fmt.Sprintf("demo-user-%d", id)
		demo.tokens[token] = demoAccount{id, token}
		return demoReply(200, map[string]any{"access_token": token, "token_type": "bearer", "scope": ""})
	}
	path, ok := strings.CutPrefix(path, "/github/api/")
	if !ok {
		return demoNotFound()
	}
	account, ok := demo.tokens[auth]
	if !ok {
		return demoReply(401, map[string]any{"message": "Bad credentials"})
	}
	viewer := account.login
	switch path {
	case "graphql":
		return demo.graphql(viewer, body)
	case "user":
		return demoReply(200, map[string]any{"id": account.id, "login": account.login, "avatar_url": demoAvatar(account.login)})
	case "search/issues":
		return demo.search(viewer, query["q"])
	}
	rest, ok := strings.CutPrefix(path, "repos/")
	if !ok {
		return demoNotFound()
	}
	owner, rest, _ := strings.Cut(rest, "/")
	name, rest, _ := strings.Cut(rest, "/")
	if strings.ToLower(owner+"/"+name) != demoRepositoryName {
		return demoNotFound()
	}
	return demo.repositoryRoute(viewer, r.Method, rest, query, body)
}

// demoASCIIEqualFold compares ASCII text without case.
func demoASCIIEqualFold(a, b string) bool {
	if len(a) != len(b) {
		return false
	}
	lower := func(c byte) byte {
		if 'A' <= c && c <= 'Z' {
			return c + 'a' - 'A'
		}
		return c
	}
	for i := 0; i < len(a); i++ {
		if lower(a[i]) != lower(b[i]) {
			return false
		}
	}
	return true
}

func (demo *demoState) search(viewer, q string) demoAnswer {
	words := strings.Fields(q)
	if !slices.ContainsFunc(words, func(word string) bool { return demoASCIIEqualFold(word, "repo:"+demoRepositoryName) }) {
		return demoReply(200, map[string]any{"total_count": 0, "items": []any{}})
	}
	var text []string
	for _, word := range words {
		if !strings.Contains(word, ":") {
			text = append(text, strings.ToLower(word))
		}
	}
	matches := func(pull *demoPull) bool {
		for _, word := range words {
			ok := true
			switch word {
			case "is:open":
				ok = !pull.closed
			case "is:closed":
				ok = pull.closed
			case "is:merged":
				ok = pull.merged
			case "is:unmerged":
				ok = !pull.merged
			case "author:@me":
				ok = pull.author == viewer
			case "review-requested:@me":
				ok = slices.Contains(pull.requested, viewer)
			}
			if !ok {
				return false
			}
		}
		title := strings.ToLower(pull.title)
		for _, word := range text {
			if !strings.Contains(title, word) {
				return false
			}
		}
		return true
	}
	items := []any{}
	for _, pull := range demo.pulls {
		if !matches(pull) {
			continue
		}
		comments := 0
		for _, comment := range demo.comments {
			if comment.pull == pull.number {
				comments++
			}
		}
		state := "open"
		if pull.closed {
			state = "closed"
		}
		var mergedAt any
		if pull.merged {
			mergedAt = demoISO(pull.updated)
		}
		items = append(items, map[string]any{
			"number": pull.number, "title": pull.title, "state": state,
			"draft": pull.draft, "pull_request": map[string]any{"merged_at": mergedAt},
			"user":       map[string]any{"login": pull.author, "avatar_url": demoAvatar(pull.author)},
			"updated_at": demoISO(pull.updated),
			"comments":   comments, "repository_url": "https://api.github.com/repos/" + demoRepositoryName,
		})
	}
	return demoReply(200, map[string]any{"total_count": len(items), "items": items})
}

func (demo *demoState) repositoryRoute(viewer, method, rest string, query map[string]string, body any) demoAnswer {
	segments := strings.Split(rest, "/")
	switch {
	case method == "GET" && segments[0] == "contents":
		path := strings.ReplaceAll(strings.Join(segments[1:], "/"), "%20", " ")
		wanted := query["ref"]
		for _, pull := range demo.pulls {
			index := slices.IndexFunc(pull.files, func(file demoFile) bool {
				return file.path == path || (file.previousPath != nil && *file.previousPath == path)
			})
			if index < 0 {
				continue
			}
			var text *string
			switch file := pull.files[index]; wanted {
			case pull.headSHA:
				text = file.new
			case pull.mergeBase, pull.baseSHA:
				text = file.old
			}
			if text != nil {
				return demoReply(200, map[string]any{
					"type": "file", "encoding": "base64", "size": len(*text),
					"content": base64.StdEncoding.EncodeToString([]byte(*text)),
				})
			}
		}
		return demoNotFound()
	case method == "GET" && len(segments) == 2 && segments[0] == "compare":
		base, head, _ := strings.Cut(segments[1], "...")
		for _, pull := range demo.pulls {
			if pull.baseSHA == base && pull.headSHA == head {
				return demoReply(200, map[string]any{"merge_base_commit": map[string]any{"sha": pull.mergeBase}})
			}
		}
		return demoNotFound()
	case method == "DELETE" && len(segments) >= 3 && segments[0] == "git" && segments[1] == "refs" && segments[2] == "heads":
		return demoAnswer{status: http.StatusNoContent}
	case len(segments) >= 2 && segments[0] == "pulls":
		number, err := strconv.ParseInt(segments[1], 10, 64)
		if err != nil || demo.pull(number) == nil {
			return demoNotFound()
		}
		return demo.pullRoute(viewer, method, number, segments[2:], query, body)
	}
	return demoNotFound()
}

func (demo *demoState) pullRoute(viewer, method string, number int64, tail []string, query map[string]string, body any) demoAnswer {
	now := demoNowSecs()
	pull := demo.pull(number)
	is := func(want string, path ...string) bool { return method == want && slices.Equal(tail, path) }
	switch {
	case is("GET"):
		repo := map[string]any{"full_name": demoRepositoryName}
		return demoReply(200, map[string]any{
			"merged": pull.merged, "head": map[string]any{"ref": pull.headRef, "repo": repo},
			"base": map[string]any{"ref": "main", "repo": repo},
		})
	case is("GET", "files"):
		if page, ok := query["page"]; ok && page != "1" {
			return demoReply(200, []any{})
		}
		files := []any{}
		for _, file := range pull.files {
			files = append(files, map[string]any{
				"filename": file.path, "previous_filename": demoNullable(file.previousPath), "status": file.status,
				"additions": file.additions, "deletions": file.deletions, "patch": demoNullable(file.patch),
			})
		}
		return demoReply(200, files)
	case is("POST", "comments"):
		id := demo.id()
		demo.threads = append(demo.threads, &demoThread{
			id:        id,
			number:    number,
			path:      demoStringOr(demoField(body, "path"), ""),
			side:      demoStringOr(demoField(body, "side"), "RIGHT"),
			line:      demoIntOr(demoField(body, "line"), 1),
			startLine: demoOptionalInt(demoField(body, "start_line")),
			startSide: demoOptionalString(demoField(body, "start_side")),
			comments:  []demoComment{{id: id, author: viewer, body: demoStringOr(demoField(body, "body"), ""), created: now}},
		})
		return demoReply(201, map[string]any{"id": id})
	case is("PUT", "merge"):
		if pull.closed || pull.draft || pull.mergeState == "DIRTY" {
			return demoReply(405, map[string]any{"message": "Pull Request is not mergeable"})
		}
		if sha, ok := demoString(demoField(body, "sha")); !ok || sha != pull.headSHA {
			return demoReply(409, map[string]any{"message": "Head branch was modified. Review and try the merge again."})
		}
		pull.merged, pull.closed, pull.updated = true, true, now
		return demoReply(200, map[string]any{
			"sha": demoSHA(fmt.Sprintf("merge-%d", number)), "merged": true, "message": "Pull Request successfully merged",
		})
	}
	return demoNotFound()
}

func demoReviewState(event string) string {
	switch event {
	case "APPROVE":
		return "APPROVED"
	case "REQUEST_CHANGES":
		return "CHANGES_REQUESTED"
	}
	return "COMMENTED"
}

func demoPageInfo() map[string]any { return map[string]any{"hasNextPage": false, "endCursor": nil} }

func demoPullRequestData(pullRequest any) demoAnswer {
	return demoData(map[string]any{"repository": map[string]any{"pullRequest": pullRequest}})
}

func (demo *demoState) graphql(viewer string, body any) demoAnswer {
	operation := ""
	if words := strings.Fields(demoStringOr(demoField(body, "query"), "")); len(words) > 1 {
		operation, _, _ = strings.Cut(words[1], "(")
	}
	vars := demoField(body, "variables")
	number, hasNumber := demoInt(demoField(vars, "number"))
	if !hasNumber {
		number, hasNumber = demoNode(demoField(vars, "pullId"), "PR_demo_")
	}
	inRepo := demoField(vars, "owner") == nil ||
		strings.ToLower(demoStringOr(demoField(vars, "owner"), "")+"/"+demoStringOr(demoField(vars, "repo"), "")) == demoRepositoryName
	var pull *demoPull
	if hasNumber && inRepo {
		pull = demo.pull(number)
	}
	now := demoNowSecs()
	notFound := func() demoAnswer { return demoGraphqlError("NOT_FOUND", "no such pull request") }
	switch operation {
	case "PullDetail":
		var repository any
		if inRepo {
			var pullRequest any
			if pull != nil {
				pullRequest = demoDetail(pull)
			}
			repository = map[string]any{
				"mergeCommitAllowed": true, "squashMergeAllowed": true, "rebaseMergeAllowed": true,
				"viewerDefaultMergeMethod": "SQUASH", "viewerPermission": "WRITE", "pullRequest": pullRequest,
			}
		}
		return demoData(map[string]any{"viewer": map[string]any{"login": viewer}, "repository": repository})
	case "PullBasics":
		var pullRequest any
		if pull != nil {
			pullRequest = map[string]any{
				"id": fmt.Sprintf("PR_demo_%d", pull.number), "headRefOid": pull.headSHA,
				"author": map[string]any{"login": pull.author},
			}
		}
		return demoData(map[string]any{"viewer": map[string]any{"login": viewer}, "repository": map[string]any{"pullRequest": pullRequest}})
	case "PullId":
		var pullRequest any
		if pull != nil {
			pullRequest = map[string]any{"id": fmt.Sprintf("PR_demo_%d", pull.number)}
		}
		return demoPullRequestData(pullRequest)
	case "PullFiles":
		if pull == nil {
			return notFound()
		}
		nodes := []any{}
		for _, file := range pull.files {
			state := "UNVIEWED"
			if demo.viewed[demoViewedKey{viewer, pull.number, file.path}] {
				state = "VIEWED"
			}
			nodes = append(nodes, map[string]any{"path": file.path, "viewerViewedState": state})
		}
		return demoPullRequestData(map[string]any{"files": map[string]any{"nodes": nodes, "pageInfo": demoPageInfo()}})
	case "PullThreads":
		if pull == nil {
			return notFound()
		}
		nodes := []any{}
		for _, thread := range demo.threads {
			if thread.number != pull.number {
				continue
			}
			if node := demo.threadJSON(thread, viewer); node != nil {
				nodes = append(nodes, node)
			}
		}
		return demoPullRequestData(map[string]any{"reviewThreads": map[string]any{"nodes": nodes, "pageInfo": demoPageInfo()}})
	case "PullConversation":
		if pull == nil {
			return notFound()
		}
		comments, reviews := []any{}, []any{}
		for _, comment := range demo.comments {
			if comment.pull == pull.number {
				comments = append(comments, map[string]any{"body": comment.body, "createdAt": demoISO(comment.created), "author": demoAuthor(comment.author)})
			}
		}
		for _, review := range demo.reviews {
			if review.number == pull.number && review.state != "PENDING" {
				reviews = append(reviews, map[string]any{
					"body": review.body, "state": review.state, "submittedAt": demoISO(review.submitted), "author": demoAuthor(review.author),
				})
			}
		}
		return demoPullRequestData(map[string]any{"comments": map[string]any{"nodes": comments}, "reviews": map[string]any{"nodes": reviews}})
	case "PendingReview":
		if pull == nil {
			return notFound()
		}
		nodes := []any{}
		for _, review := range demo.reviews {
			if review.number != pull.number || review.state != "PENDING" || review.author != viewer {
				continue
			}
			count := 0
			for _, thread := range demo.threads {
				for _, comment := range thread.comments {
					if comment.review != nil && *comment.review == review.id {
						count++
					}
				}
			}
			nodes = append(nodes, map[string]any{
				"id": fmt.Sprintf("PRR_demo_%d", review.id), "viewerDidAuthor": true, "comments": map[string]any{"totalCount": count},
			})
		}
		return demoPullRequestData(map[string]any{"reviews": map[string]any{"nodes": nodes}})
	case "NodePull":
		threadID, isThread := demoNode(demoField(vars, "id"), "PRRT_demo_")
		commentID, isComment := demoNode(demoField(vars, "id"), "PRRC_demo_")
		var node any
		for _, thread := range demo.threads {
			if (isThread && thread.id == threadID) ||
				(isComment && slices.ContainsFunc(thread.comments, func(comment demoComment) bool { return comment.id == commentID })) {
				node = map[string]any{"pullRequest": map[string]any{
					"number": thread.number, "repository": map[string]any{"nameWithOwner": demoRepositoryName},
				}}
				break
			}
		}
		return demoData(map[string]any{"node": node})
	case "MarkViewed", "UnmarkViewed":
		path, hasPath := demoString(demoField(vars, "path"))
		if !hasNumber || !hasPath {
			return demoGraphqlError("NOT_FOUND", "no such file")
		}
		key := demoViewedKey{viewer, number, path}
		if operation == "MarkViewed" {
			demo.viewed[key] = true
		} else {
			delete(demo.viewed, key)
		}
		return demoData(map[string]any{"markFileAsViewed": map[string]any{"clientMutationId": nil}})
	case "AddReview":
		if pull == nil {
			return notFound()
		}
		id := demo.id()
		state := "PENDING"
		if event, ok := demoString(demoField(vars, "event")); ok {
			state = demoReviewState(event)
		}
		demo.reviews = append(demo.reviews, &demoReview{
			id: id, number: pull.number, author: viewer, state: state,
			body: demoStringOr(demoField(vars, "body"), ""), submitted: now,
		})
		return demoData(map[string]any{"addPullRequestReview": map[string]any{"pullRequestReview": map[string]any{"id": fmt.Sprintf("PRR_demo_%d", id)}}})
	case "AddThread":
		reviewID, ok := demoNode(demoField(vars, "reviewId"), "PRR_demo_")
		if !ok {
			return demoGraphqlError("NOT_FOUND", "no such review")
		}
		index := slices.IndexFunc(demo.reviews, func(review *demoReview) bool { return review.id == reviewID })
		if index < 0 {
			return demoGraphqlError("NOT_FOUND", "no such review")
		}
		id := demo.id()
		thread := &demoThread{
			id:        id,
			number:    demo.reviews[index].number,
			path:      demoStringOr(demoField(vars, "path"), ""),
			side:      demoStringOr(demoField(vars, "side"), "RIGHT"),
			line:      demoIntOr(demoField(vars, "line"), 1),
			startLine: demoOptionalInt(demoField(vars, "startLine")),
			startSide: demoOptionalString(demoField(vars, "startSide")),
			comments: []demoComment{{
				id: id, author: viewer, body: demoStringOr(demoField(vars, "body"), ""), created: now, review: &reviewID,
			}},
		}
		node := demo.threadJSON(thread, viewer)
		demo.threads = append(demo.threads, thread)
		return demoData(map[string]any{"addPullRequestReviewThread": map[string]any{"thread": node}})
	case "AddReply":
		threadID, ok := demoNode(demoField(vars, "threadId"), "PRRT_demo_")
		if !ok {
			return demoGraphqlError("NOT_FOUND", "no such thread")
		}
		// The id is taken before the thread is looked up, as in the Orbit 0.5.1 demo.
		id := demo.id()
		comment := demoComment{id: id, author: viewer, body: demoStringOr(demoField(vars, "body"), ""), created: now}
		if reviewID, ok := demoNode(demoField(vars, "reviewId"), "PRR_demo_"); ok {
			comment.review = &reviewID
		}
		node := demo.commentJSON(comment, viewer)
		index := slices.IndexFunc(demo.threads, func(thread *demoThread) bool { return thread.id == threadID })
		if index < 0 {
			return demoGraphqlError("NOT_FOUND", "no such thread")
		}
		demo.threads[index].comments = append(demo.threads[index].comments, comment)
		return demoData(map[string]any{"addPullRequestReviewThreadReply": map[string]any{"comment": node}})
	case "UpdateComment", "DeleteComment":
		id, ok := demoNode(demoField(vars, "id"), "PRRC_demo_")
		if !ok {
			return demoGraphqlError("NOT_FOUND", "no such comment")
		}
		byID := func(comment demoComment) bool { return comment.id == id }
		threadIndex := slices.IndexFunc(demo.threads, func(thread *demoThread) bool { return slices.ContainsFunc(thread.comments, byID) })
		if threadIndex < 0 {
			return demoGraphqlError("NOT_FOUND", "no such comment")
		}
		thread := demo.threads[threadIndex]
		index := slices.IndexFunc(thread.comments, byID)
		if thread.comments[index].author != viewer {
			return demoGraphqlError("FORBIDDEN", "You can only change your own comments.")
		}
		if operation == "DeleteComment" {
			thread.comments = slices.Delete(thread.comments, index, index+1)
			if len(thread.comments) == 0 {
				demo.threads = slices.Delete(demo.threads, threadIndex, threadIndex+1)
			}
			return demoData(map[string]any{"deletePullRequestReviewComment": map[string]any{"pullRequestReview": nil}})
		}
		thread.comments[index].body = demoStringOr(demoField(vars, "body"), "")
		node := demo.commentJSON(thread.comments[index], viewer)
		return demoData(map[string]any{"updatePullRequestReviewComment": map[string]any{"pullRequestReviewComment": node}})
	case "ResolveThread", "UnresolveThread":
		id, ok := demoNode(demoField(vars, "id"), "PRRT_demo_")
		if !ok {
			return demoGraphqlError("NOT_FOUND", "no such thread")
		}
		index := slices.IndexFunc(demo.threads, func(thread *demoThread) bool { return thread.id == id })
		if index < 0 {
			return demoGraphqlError("NOT_FOUND", "no such thread")
		}
		thread := demo.threads[index]
		thread.resolved = operation == "ResolveThread"
		field := "unresolveReviewThread"
		if thread.resolved {
			field = "resolveReviewThread"
		}
		return demoData(map[string]any{field: map[string]any{"thread": demo.threadJSON(thread, viewer)}})
	case "SubmitReview", "DeleteReview":
		key := "id"
		if operation == "SubmitReview" {
			key = "reviewId"
		}
		id, ok := demoNode(demoField(vars, key), "PRR_demo_")
		if !ok {
			return demoGraphqlError("NOT_FOUND", "no such review")
		}
		index := slices.IndexFunc(demo.reviews, func(review *demoReview) bool { return review.id == id && review.author == viewer })
		if index < 0 {
			return demoGraphqlError("NOT_FOUND", "no such review")
		}
		reviewID := fmt.Sprintf("PRR_demo_%d", id)
		if operation == "DeleteReview" {
			demo.reviews = slices.Delete(demo.reviews, index, index+1)
			for _, thread := range demo.threads {
				thread.comments = slices.DeleteFunc(thread.comments, func(comment demoComment) bool {
					return comment.review != nil && *comment.review == id
				})
			}
			demo.threads = slices.DeleteFunc(demo.threads, func(thread *demoThread) bool { return len(thread.comments) == 0 })
			return demoData(map[string]any{"deletePullRequestReview": map[string]any{"pullRequestReview": map[string]any{"id": reviewID}}})
		}
		review := demo.reviews[index]
		review.state = demoReviewState(demoStringOr(demoField(vars, "event"), "COMMENT"))
		review.body = demoStringOr(demoField(vars, "body"), "")
		review.submitted = now
		return demoData(map[string]any{"submitPullRequestReview": map[string]any{"pullRequestReview": map[string]any{"id": reviewID}}})
	}
	return demoGraphqlError("NOT_FOUND", "the demo GitHub does not know this query")
}
