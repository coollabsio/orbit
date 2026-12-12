// Package search is ⌘K: one query over every kind of item. Each source is the search of its kind's store,
// with that kind's own access rules; the service asks them (a few at a time, each with a time budget), then
// merges by tier. Matching is loosened only when it finds too little: every word first, then any word, then
// the typo-corrected words.
package search

import (
	"context"
	"errors"
	"fmt"
	"log/slog"
	"slices"
	"strings"
	"sync"
	"time"

	"github.com/coollabsio/orbit/server/internal/access"
	"github.com/coollabsio/orbit/server/internal/chat"
	"github.com/coollabsio/orbit/server/internal/instance"
	"github.com/coollabsio/orbit/server/internal/mailstore"
	"github.com/coollabsio/orbit/server/internal/pages"
	"github.com/coollabsio/orbit/server/internal/platform/db"
	"github.com/coollabsio/orbit/server/internal/platform/id"
	"github.com/coollabsio/orbit/server/internal/platform/jsonx"
	"github.com/coollabsio/orbit/server/internal/platform/searchtext"
	"github.com/coollabsio/orbit/server/internal/platform/timestamp"
	"github.com/coollabsio/orbit/server/internal/searchindex"
	"github.com/coollabsio/orbit/server/internal/tasks"
)

// SectionKind is a tab of ⌘K, and a section of its All tab.
type SectionKind string

const (
	SectionTasks  SectionKind = "tasks"
	SectionDocs   SectionKind = "docs"
	SectionChat   SectionKind = "chat"
	SectionMail   SectionKind = "mail"
	SectionPeople SectionKind = "people"
)

// ParseSectionKind parses a section name.
func ParseSectionKind(value string) (SectionKind, bool) {
	switch kind := SectionKind(value); kind {
	case SectionTasks, SectionDocs, SectionChat, SectionMail, SectionPeople:
		return kind, true
	}
	return "", false
}

// UnmarshalText accepts only the known sections, so a decoder refuses another value.
func (k *SectionKind) UnmarshalText(text []byte) error {
	kind, ok := ParseSectionKind(string(text))
	if !ok {
		return fmt.Errorf("unknown section %q", text)
	}
	*k = kind
	return nil
}

// PersonHit is a member of the workspace.
type PersonHit struct {
	ID              id.ID                   `json:"id"`
	DisplayName     string                  `json:"display_name"`
	Email           string                  `json:"email"`
	Title           *string                 `json:"title"`
	TitleHighlights []searchindex.TextRange `json:"title_highlights"`
}

// Item is one result: a hit of one kind, encoded with its "kind" first.
type Item struct {
	Kind  string
	Value any
	// key identifies the item across tiers, so a looser tier does not repeat it.
	key string
}

// MarshalJSON writes {"kind": …, the hit's fields}.
func (i Item) MarshalJSON() ([]byte, error) {
	body, err := jsonx.Marshal(i.Value)
	if err != nil {
		return nil, err
	}
	if len(body) < 2 || body[0] != '{' {
		return nil, fmt.Errorf("search item %s is not an object", i.Kind)
	}
	out := make([]byte, 0, len(body)+len(i.Kind)+12)
	out = append(out, `{"kind":"`...)
	out = append(out, i.Kind...)
	out = append(out, '"')
	if len(body) > 2 {
		out = append(out, ',')
	}
	return append(out, body[1:]...), nil
}

func taskItem(hit tasks.TaskHit) Item {
	return Item{Kind: "task", Value: hit, key: "task:" + hit.ID.String()}
}
func taskCommentItem(hit tasks.TaskCommentHit) Item {
	return Item{Kind: "task_comment", Value: hit, key: "task_comment:" + hit.CommentID.String()}
}
func projectItem(hit tasks.ProjectHit) Item {
	return Item{Kind: "project", Value: hit, key: "project:" + hit.ID.String()}
}
func pullItem(hit tasks.PullHit) Item {
	return Item{Kind: "pull", Value: hit, key: fmt.Sprintf("pull:%s#%d", hit.Repository, hit.Number)}
}
func pageItem(hit pages.SearchResult) Item {
	return Item{Kind: "page", Value: hit, key: "page:" + hit.ID.String()}
}
func pageCommentItem(hit pages.PageCommentHit) Item {
	return Item{Kind: "page_comment", Value: hit, key: "page_comment:" + hit.CommentID.String()}
}
func conversationItem(hit chat.ConversationHit) Item {
	return Item{Kind: "conversation", Value: hit, key: "conversation:" + hit.ID.String()}
}
func messageItem(hit chat.SearchHitRecord) Item {
	return Item{Kind: "message", Value: hit, key: "message:" + hit.Message.ID.String()}
}
func mailItem(hit mailstore.MailThreadSummary) Item {
	return Item{Kind: "mail", Value: hit, key: "mail:" + hit.ID.String()}
}
func personItem(hit PersonHit) Item {
	return Item{Kind: "person", Value: hit, key: "person:" + hit.ID.String()}
}

// Section is a section of the results.
type Section struct {
	Kind SectionKind `json:"kind"`
	// Total is the matches found (within the candidate cap of each source).
	Total uint32 `json:"total"`
	// More: more matched than Total counts.
	More  bool   `json:"more"`
	Items []Item `json:"items"`
}

// Results is the answer of a search.
type Results struct {
	// Top is the best few results across sections (All tab only); they are not repeated below.
	Top []Item `json:"top"`
	// Sections with results, in a fixed order (the client puts the part of the app in view first).
	Sections []Section `json:"sections"`
	// Corrected is the words searched for after typo correction, when only they found something.
	Corrected *string `json:"corrected"`
	// Partial: a source took too long or failed and is left out.
	Partial bool `json:"partial"`
	// Suggestions are filters the query's words may mean ("from Sam", "last week"), for the user to take.
	Suggestions []Suggestion `json:"suggestions"`
}

// VisitKind is a kind of item whose opening a client records for ⌘K's recent items (docs record theirs with
// POST /pages/{page_id}/visit).
type VisitKind string

const (
	VisitTask         VisitKind = "task"
	VisitConversation VisitKind = "conversation"
	VisitMail         VisitKind = "mail"
)

// UnmarshalText accepts only the known kinds.
func (k *VisitKind) UnmarshalText(text []byte) error {
	switch kind := VisitKind(text); kind {
	case VisitTask, VisitConversation, VisitMail:
		*k = kind
		return nil
	}
	return fmt.Errorf("unknown visit kind %q", text)
}

// RecentItems is what the caller opened recently, newest first.
type RecentItems struct {
	// Items are tasks, docs, conversations and mail threads the caller may still open.
	Items []Item `json:"items"`
}

// VisitsKept are the visits kept per member and workspace.
const VisitsKept = 50

// RecentMax is how many recent items a list shows at most.
const RecentMax = 30

// Restriction is what a credential may search (an API token): the sections its scopes read, and its approved
// projects. A member's own search has no restriction.
type Restriction struct {
	// Sections it may read; nil: every section.
	Sections []SectionKind
	// Projects: tasks, comments and the projects of these projects only; nil: every project the member sees.
	Projects []id.ID
}

func (r Restriction) allowed(section SectionKind) bool {
	return r.Sections == nil || slices.Contains(r.Sections, section)
}

// Request is a search: the words, and a tab (empty: All).
type Request struct {
	Q       string
	Section SectionKind
	// TasksOnly keeps the task rows of the Tasks section: no comments, projects or pull requests (a task
	// picker). The section limit then counts tasks only.
	TasksOnly bool
	// UTCOffset is the caller's clock, in minutes ahead of UTC (dates of filters and suggestions).
	UTCOffset int
}

const (
	// sectionLimit is the results the All tab shows for each section; a tab shows scopedLimit.
	sectionLimit = 5
	scopedLimit  = 30
	topLimit     = 3
	// enough: fewer results than this try the next, looser tier.
	enough = 3
	// parallel is the sources asked at once: a keystroke must not take the whole connection pool.
	parallel = 4
	// sourceBudget: a source slower than this is left out of the answer.
	sourceBudget = 800 * time.Millisecond
	// vocabularyTTL is how long a workspace's typo vocabulary is reused, and vocabularyCache how many are kept.
	vocabularyTTL   = 10 * time.Minute
	vocabularyCache = 64
)

// vocabularyWait is how long a search waits for a vocabulary that is still being built (a variable: the tests
// wait for the build, so a slow test machine does not lose the typo corrections).
var vocabularyWait = 400 * time.Millisecond

// ErrNotFound: the workspace was not found (or the caller is no member).
var ErrNotFound = errors.New("workspace was not found")

type sourceResult struct {
	section SectionKind
	found   searchindex.Found[Item]
}

// Service runs ⌘K's searches.
type Service struct {
	db       *db.Database
	pages    *pages.Store
	tasks    *tasks.Store
	chat     *chat.Store
	mail     *mailstore.Store
	instance *instance.Store

	mu           sync.Mutex
	vocabularies map[id.ID]*vocabularyEntry
}

// vocabularyEntry is a workspace's typo vocabulary in the cache.
type vocabularyEntry struct {
	// ready is the one built last, and builtAt when.
	ready   *searchtext.Vocabulary
	builtAt time.Time
	// building is closed when the build under way ends; built then holds its result (nil when it failed).
	building chan struct{}
	built    *searchtext.Vocabulary
	// used is when a search last asked for it.
	used time.Time
}

// NewService makes the search over database, with the chat and mail stores the server already has.
func NewService(database *db.Database, chatStore *chat.Store, mail *mailstore.Store) *Service {
	return &Service{
		db:           database,
		pages:        pages.NewStore(database),
		tasks:        tasks.NewStore(database),
		chat:         chatStore,
		mail:         mail,
		instance:     instance.NewStore(database),
		vocabularies: map[id.ID]*vocabularyEntry{},
	}
}

// Search searches every kind the caller may read (a guest: chat only).
func (s *Service) Search(ctx context.Context, workspaceID, userID id.ID, request Request) (Results, error) {
	return s.SearchRestricted(ctx, workspaceID, userID, request, Restriction{})
}

// SearchRestricted searches what the caller may read within restriction (an API token's).
func (s *Service) SearchRestricted(ctx context.Context, workspaceID, userID id.ID, request Request,
	restriction Restriction) (Results, error) {
	actor, err := access.ChatActor(ctx, s.db.Pool(), workspaceID, userID)
	if err != nil {
		return Results{}, err
	}
	if actor == nil {
		return Results{}, ErrNotFound
	}
	guest := actor.IsGuest()
	// Mail is off for the whole instance until an admin turns it on.
	mail, err := s.instance.MailEnabled(ctx)
	if err != nil {
		return Results{}, err
	}
	// Without a mail store (no app key) there is no mail to search.
	mail = mail && s.mail != nil
	// The first keystrokes start the build, so a typo search later finds it ready.
	if !guest {
		s.warmVocabulary(workspaceID)
	}
	query := searchtext.ParseWith(request.Q, Accepts)
	if query.IsEmpty() && len(query.Filters) == 0 {
		return emptyResults(), nil
	}
	now := timestamp.Now().Int64()
	filters, unresolved, err := resolveFilters(ctx, s.db, s.chat, workspaceID, userID, query, now, request.UTCOffset)
	if err != nil {
		return Results{}, err
	}
	if len(unresolved) > 0 {
		// an `in:` that names nothing is text (in:quokkalab finds the task that says it)
		query = searchtext.ParseWith(request.Q, func(key, value string) bool {
			return Accepts(key, value) && !slices.Contains(unresolved, searchtext.Filter{Key: key, Value: value})
		})
	}
	filters.Grant = restriction.Projects
	suggestions := suggest(ctx, asker{
		db: s.db, chat: s.chat, workspaceID: workspaceID, userID: userID, guest: guest,
		mail:     mail && restriction.allowed(SectionMail),
		people:   restriction.allowed(SectionPeople),
		channels: restriction.allowed(SectionChat),
		tasks:    restriction.allowed(SectionTasks),
		projects: restriction.Projects,
		today:    filters.Today,
		offset:   int64(request.UTCOffset) * 60 * 1000,
	}, request.Q)
	limit := sectionLimit
	if request.Section != "" {
		limit = scopedLimit
	}
	wanted := func(section SectionKind) bool {
		return restriction.allowed(section) && (request.Section == "" || request.Section == section) &&
			(!guest || section == SectionChat) && (mail || section != SectionMail)
	}

	results, partial := s.run(ctx, workspaceID, userID, query, filters, searchtext.ModeAll, false, limit, wanted, request.TasksOnly)
	var corrected *string
	if count(results) < enough && len(query.Terms) > 1 {
		looser, late := s.run(ctx, workspaceID, userID, query, filters, searchtext.ModeAny, false, limit, wanted, request.TasksOnly)
		partial = partial || late
		results = merge(results, looser)
	}
	if count(results) < enough {
		if vocabulary := s.vocabulary(workspaceID, guest); vocabulary != nil {
			if fixed, ok := vocabulary.CorrectQuery(query); ok {
				typo, late := s.run(ctx, workspaceID, userID, fixed, filters, searchtext.ModeAll, true, limit, wanted, request.TasksOnly)
				partial = partial || late
				// the correction is named only when it adds a result the looser tiers did not find
				before := count(results)
				results = merge(results, typo)
				if count(results) > before {
					words := make([]string, 0, len(fixed.Terms))
					for _, term := range fixed.Terms {
						words = append(words, strings.Join(term.Parts, " "))
					}
					text := strings.Join(words, " ")
					corrected = &text
				}
			}
		}
	}
	found := assemble(results, request.Section == "", limit, corrected, partial)
	found.Suggestions = suggestions
	return found, nil
}

func emptyResults() Results {
	return Results{Top: []Item{}, Sections: []Section{}, Suggestions: []Suggestion{}}
}

// RecordVisit records that the caller opened an item, for their recent items. The item is not checked here:
// the list shows only what the caller may open when it is read.
func (s *Service) RecordVisit(ctx context.Context, workspaceID, userID id.ID, kind VisitKind, itemID id.ID) error {
	actor, err := access.ChatActor(ctx, s.db.Pool(), workspaceID, userID)
	if err != nil {
		return err
	}
	if actor == nil {
		return ErrNotFound
	}
	tx, err := s.db.WorkspaceTransaction(ctx, workspaceID.String())
	if err != nil {
		return err
	}
	defer tx.Rollback() //nolint:errcheck // a no-op after Commit
	if _, err := tx.ExecContext(ctx, "INSERT INTO search_visits (workspace_id, user_id, kind, item_id, visited_at) "+
		"VALUES ($1, $2, $3, $4, $5) ON CONFLICT (user_id, item_id) DO UPDATE SET "+
		// the latest visit says what the item is: a wrong kind or workspace recorded once does not stay
		"workspace_id = excluded.workspace_id, kind = excluded.kind, visited_at = CASE WHEN excluded.visited_at > search_visits.visited_at "+
		"THEN excluded.visited_at ELSE search_visits.visited_at END",
		workspaceID, userID, string(kind), itemID, timestamp.Now().Int64()); err != nil {
		return err
	}
	// the newest few per member and workspace stay
	if _, err := tx.ExecContext(ctx, "DELETE FROM search_visits WHERE workspace_id = $1 AND user_id = $2 "+
		"AND item_id NOT IN (SELECT item_id FROM search_visits WHERE workspace_id = $1 AND user_id = $2 "+
		"ORDER BY visited_at DESC, item_id LIMIT $3)", workspaceID, userID, int64(VisitsKept)); err != nil {
		return err
	}
	return tx.Commit()
}

// Recent is the tasks, docs, conversations and mail threads the caller opened most recently and may still
// open, newest first, at most limit (a guest: conversations only).
func (s *Service) Recent(ctx context.Context, workspaceID, userID id.ID, limit int) (RecentItems, error) {
	actor, err := access.ChatActor(ctx, s.db.Pool(), workspaceID, userID)
	if err != nil {
		return RecentItems{}, err
	}
	if actor == nil {
		return RecentItems{}, ErrNotFound
	}
	guest := actor.IsGuest()
	mail, err := s.instance.MailEnabled(ctx)
	if err != nil {
		return RecentItems{}, err
	}
	mail = mail && s.mail != nil
	rows, err := s.db.Pool().QueryContext(ctx, "SELECT kind, item_id, visited_at FROM search_visits "+
		"WHERE workspace_id = $1 AND user_id = $2 ORDER BY visited_at DESC, item_id LIMIT $3",
		workspaceID, userID, int64(VisitsKept))
	if err != nil {
		return RecentItems{}, err
	}
	visited := map[id.ID]int64{}
	var taskIDs, conversationIDs, threadIDs []id.ID
	for rows.Next() {
		var kind, itemID string
		var visitedAt int64
		if err := rows.Scan(&kind, &itemID, &visitedAt); err != nil {
			rows.Close()
			return RecentItems{}, err
		}
		parsed, err := id.Parse(itemID)
		if err != nil {
			continue
		}
		visited[parsed] = visitedAt
		switch {
		case kind == "task" && !guest:
			taskIDs = append(taskIDs, parsed)
		case kind == "conversation":
			conversationIDs = append(conversationIDs, parsed)
		case kind == "mail" && mail && !guest:
			threadIDs = append(threadIDs, parsed)
		}
	}
	rows.Close()
	if err := rows.Err(); err != nil {
		return RecentItems{}, err
	}
	type dated struct {
		at   int64
		item Item
	}
	var items []dated
	// A source that fails is left out, as in a search.
	if !guest {
		if list, err := s.pages.RecentPages(ctx, workspaceID, userID, limit); err != nil {
			slog.Debug("recent docs failed", "error", err.Error())
		} else {
			for _, page := range list.Items {
				items = append(items, dated{page.VisitedAt.Int64(), pageItem(pages.SearchResult{
					ID: page.ID, ParentID: page.ParentID, TeamspaceID: page.TeamspaceID, Private: page.Private,
					Title: page.Title, Icon: page.Icon, Snippet: "", SnippetHighlights: []pages.TextRange{},
					TitleHighlights: []pages.TextRange{}, DatabaseTitle: page.DatabaseTitle,
				})})
			}
		}
		if hits, err := s.tasks.TasksByIDs(ctx, workspaceID, userID, taskIDs); err != nil {
			slog.Debug("recent tasks failed", "error", err.Error())
		} else {
			for _, hit := range hits {
				items = append(items, dated{visited[hit.ID], taskItem(hit)})
			}
		}
	}
	if hits, err := s.chat.ConversationsByIDs(ctx, workspaceID, userID, conversationIDs); err != nil {
		slog.Debug("recent conversations failed", "error", err.Error())
	} else {
		for _, hit := range hits {
			items = append(items, dated{visited[hit.ID], conversationItem(hit)})
		}
	}
	if len(threadIDs) > 0 {
		if hits, err := s.mail.ThreadsByIDs(ctx, workspaceID, userID, threadIDs); err != nil {
			slog.Debug("recent mail failed", "error", err.Error())
		} else {
			for _, hit := range hits {
				items = append(items, dated{visited[hit.ID], mailItem(hit)})
			}
		}
	}
	slices.SortStableFunc(items, func(a, b dated) int { return compareInt64(b.at, a.at) })
	if len(items) > limit {
		items = items[:limit]
	}
	out := RecentItems{Items: make([]Item, 0, len(items))}
	for _, entry := range items {
		out.Items = append(out.Items, entry.item)
	}
	return out, nil
}

// MatchingTaskIDs is the live tasks the caller sees that match q (title, description, comments, identifier);
// complete is false when more matched than the ids hold.
func (s *Service) MatchingTaskIDs(ctx context.Context, workspaceID, userID id.ID, q string) ([]id.ID, bool, error) {
	query := searchtext.Parse(q, nil)
	if query.IsEmpty() {
		return []id.ID{}, true, nil
	}
	ids, complete, err := s.tasks.MatchingTaskIDs(ctx, workspaceID, userID, query)
	if errors.Is(err, access.ErrNotFound) || errors.Is(err, tasks.ErrNotFound) {
		return nil, false, ErrNotFound
	}
	return ids, complete, err
}

// source runs one source within sourceBudget; nil when it failed or took too long.
func source[T any](ctx context.Context, section SectionKind, wrap func(T) Item,
	run func(ctx context.Context) (searchindex.Found[T], error)) func() *sourceResult {
	return func() *sourceResult {
		budget, cancel := context.WithTimeout(ctx, sourceBudget)
		defer cancel()
		found, err := run(budget)
		// a source that answers after its budget is late too, even when it succeeded
		if err != nil || budget.Err() != nil {
			if budget.Err() != nil {
				slog.Debug("a search source took too long", "section", string(section))
			} else {
				slog.Debug("a search source failed", "section", string(section), "error", err.Error())
			}
			return nil
		}
		return &sourceResult{section: section, found: searchindex.Map(found, wrap)}
	}
}

func (s *Service) run(ctx context.Context, workspaceID, userID id.ID, query searchtext.Query,
	filters *searchindex.Filters, mode searchtext.Mode, corrected bool, limit int,
	wanted func(SectionKind) bool, tasksOnly bool) ([]sourceResult, bool) {
	w, u, q, f := workspaceID, userID, query, filters
	var sources []func() *sourceResult
	// a source that cannot apply every filter of the query is left out
	applies := filters.AppliesTo
	if wanted(SectionTasks) {
		if applies(searchindex.SourceTasks) {
			sources = append(sources, source(ctx, SectionTasks, taskItem,
				func(ctx context.Context) (searchindex.Found[tasks.TaskHit], error) {
					return s.tasks.SearchTasksRanked(ctx, w, u, q, f, mode, corrected, limit)
				}))
		}
		if applies(searchindex.SourceTaskComments) && !tasksOnly {
			sources = append(sources, source(ctx, SectionTasks, taskCommentItem,
				func(ctx context.Context) (searchindex.Found[tasks.TaskCommentHit], error) {
					return s.tasks.SearchTaskComments(ctx, w, u, q, f, mode, corrected, limit)
				}))
		}
		// the project and pull request searches know no grant: a token's search leaves them out
		if applies(searchindex.SourceOther) && filters.Grant == nil && !tasksOnly {
			sources = append(sources, source(ctx, SectionTasks, projectItem,
				func(ctx context.Context) (searchindex.Found[tasks.ProjectHit], error) {
					return s.tasks.SearchProjects(ctx, w, u, q, mode, corrected, limit)
				}), source(ctx, SectionTasks, pullItem,
				func(ctx context.Context) (searchindex.Found[tasks.PullHit], error) {
					return s.tasks.SearchPulls(ctx, w, u, q, mode, corrected, limit)
				}))
		}
	}
	if wanted(SectionDocs) {
		if applies(searchindex.SourcePages) {
			sources = append(sources, source(ctx, SectionDocs, pageItem,
				func(ctx context.Context) (searchindex.Found[pages.SearchResult], error) {
					return s.pages.SearchPagesRanked(ctx, w, u, q, f, mode, corrected, limit)
				}))
		}
		if applies(searchindex.SourcePageComments) {
			sources = append(sources, source(ctx, SectionDocs, pageCommentItem,
				func(ctx context.Context) (searchindex.Found[pages.PageCommentHit], error) {
					return s.pages.SearchPageComments(ctx, w, u, q, f, mode, corrected, limit)
				}))
		}
	}
	if wanted(SectionChat) {
		if applies(searchindex.SourceOther) {
			sources = append(sources, source(ctx, SectionChat, conversationItem,
				func(ctx context.Context) (searchindex.Found[chat.ConversationHit], error) {
					return s.chat.SearchConversations(ctx, w, u, q, mode, corrected, limit)
				}))
		}
		if applies(searchindex.SourceMessages) {
			sources = append(sources, source(ctx, SectionChat, messageItem,
				func(ctx context.Context) (searchindex.Found[chat.SearchHitRecord], error) {
					return s.chat.SearchMessagesRanked(ctx, w, u, q, f, mode, corrected, limit)
				}))
		}
	}
	if wanted(SectionMail) && applies(searchindex.SourceMail) {
		sources = append(sources, source(ctx, SectionMail, mailItem,
			func(ctx context.Context) (searchindex.Found[mailstore.MailThreadSummary], error) {
				return s.mail.SearchThreadsRanked(ctx, w, u, q, f, mode, corrected, limit)
			}))
	}
	if wanted(SectionPeople) && applies(searchindex.SourceOther) {
		sources = append(sources, source(ctx, SectionPeople, personItem,
			func(ctx context.Context) (searchindex.Found[PersonHit], error) {
				return s.searchPeople(ctx, w, q, mode, corrected, limit)
			}))
	}
	// At most `parallel` at once; the results keep the order of the sources.
	answers := make([]*sourceResult, len(sources))
	slots := make(chan struct{}, parallel)
	var wg sync.WaitGroup
	for index, run := range sources {
		wg.Add(1)
		go func() {
			defer wg.Done()
			slots <- struct{}{}
			defer func() { <-slots }()
			answers[index] = run()
		}()
	}
	wg.Wait()
	results := make([]sourceResult, 0, len(answers))
	for _, answer := range answers {
		if answer != nil {
			results = append(results, *answer)
		}
	}
	return results, len(results) < len(sources)
}

// searchPeople finds members of the workspace (not suspended), by name, email or title.
func (s *Service) searchPeople(ctx context.Context, workspaceID id.ID, query searchtext.Query,
	mode searchtext.Mode, corrected bool, limit int) (searchindex.Found[PersonHit], error) {
	sql := db.NewSqlBuilder("SELECT users.id AS id, users.display_name AS display_name, users.email AS email, " +
		"users.title AS title, users.updated_at AS updated_at FROM memberships " +
		"JOIN users ON users.id = memberships.user_id WHERE memberships.workspace_id = ")
	sql.PushBind(workspaceID).Push(" AND users.suspended_at IS NULL AND ")
	searchindex.PushWordsLike(sql, []string{"users.display_name", "users.email", "users.title"}, query, mode)
	// one row more than the candidates says that more people matched than the total counts
	candidates := limit * 3
	sql.Push(" ORDER BY users.display_name LIMIT ").PushBind(int64(candidates + 1))
	rows, err := s.db.Pool().QueryContext(ctx, sql.SQL(), sql.Args()...)
	if err != nil {
		return searchindex.Found[PersonHit]{}, err
	}
	defer rows.Close()
	var items []searchindex.Ranked[PersonHit]
	read := 0
	for rows.Next() {
		read++
		if read > candidates {
			break
		}
		var rawID, name, email string
		var title *string
		var updatedAt int64
		if err := rows.Scan(&rawID, &name, &email, &title, &updatedAt); err != nil {
			return searchindex.Found[PersonHit]{}, err
		}
		personID, err := id.Parse(rawID)
		if err != nil {
			continue
		}
		titleText := ""
		if title != nil {
			titleText = *title
		}
		items = append(items, searchindex.Ranked[PersonHit]{
			Score:     searchtext.Rank(query, name, []string{email, titleText}, corrected),
			UpdatedAt: updatedAt,
			Item: PersonHit{ID: personID, DisplayName: name, Email: email, Title: title,
				TitleHighlights: searchindex.TextRanges(searchtext.Highlight(name, query))},
		})
	}
	if err := rows.Err(); err != nil {
		return searchindex.Found[PersonHit]{}, err
	}
	found := searchindex.Finish(items, len(items), limit)
	found.Capped = found.Capped || read > candidates
	return found, nil
}

// vocabulary is the workspace's typo vocabulary: the one built last (even an old one, while a new one is
// built), or the one being built when it comes within vocabularyWait.
// A guest gets none: the vocabulary holds what every member sees, and a guest sees less.
func (s *Service) vocabulary(workspaceID id.ID, guest bool) *searchtext.Vocabulary {
	if guest {
		return nil
	}
	ready, building := s.warmVocabulary(workspaceID)
	if ready != nil || building == nil {
		return ready
	}
	select {
	case <-building:
	case <-time.After(vocabularyWait):
		return nil
	}
	s.mu.Lock()
	defer s.mu.Unlock()
	if entry := s.vocabularies[workspaceID]; entry != nil {
		return entry.ready
	}
	return nil
}

// warmVocabulary starts a build of the workspace's vocabulary in the background when it has none or an old
// one, so a search that needs it later rarely waits. It returns the vocabulary built last and the build under
// way.
func (s *Service) warmVocabulary(workspaceID id.ID) (*searchtext.Vocabulary, chan struct{}) {
	s.mu.Lock()
	defer s.mu.Unlock()
	now := time.Now()
	entry := s.vocabularies[workspaceID]
	if entry == nil {
		entry = &vocabularyEntry{used: now}
		s.vocabularies[workspaceID] = entry
	}
	entry.used = now
	fresh := entry.ready != nil && now.Sub(entry.builtAt) < vocabularyTTL
	if !fresh && entry.building == nil {
		done := make(chan struct{})
		entry.building = done
		go func() {
			vocabulary := s.buildVocabulary(workspaceID)
			s.mu.Lock()
			if current := s.vocabularies[workspaceID]; current != nil {
				current.building = nil
				if vocabulary != nil {
					current.ready = vocabulary
					current.builtAt = time.Now()
				}
			}
			s.mu.Unlock()
			// a failed build wakes the waiters with nothing; the next search tries again
			close(done)
		}()
	}
	ready, building := entry.ready, entry.building
	if len(s.vocabularies) > vocabularyCache {
		// the least recently used one goes, unless it is being built
		var oldest id.ID
		var oldestUsed time.Time
		found := false
		for key, other := range s.vocabularies {
			if key == workspaceID || other.building != nil {
				continue
			}
			if !found || other.used.Before(oldestUsed) {
				oldest, oldestUsed, found = key, other.used, true
			}
		}
		if found {
			delete(s.vocabularies, oldest)
		}
	}
	return ready, building
}

// buildVocabulary reads the words of the titles and names that every member of the workspace sees (not
// private projects, private pages, private channels, DMs or mail): a correction must not tell a caller that a
// word exists where they cannot look. nil when a read fails.
func (s *Service) buildVocabulary(workspaceID id.ID) *searchtext.Vocabulary {
	ctx, cancel := context.WithTimeout(context.Background(), time.Minute)
	defer cancel()
	sources := []string{
		"SELECT tasks.title AS text FROM tasks JOIN projects ON projects.id = tasks.project_id " +
			"WHERE tasks.workspace_id = $1 AND tasks.deleted_at IS NULL AND projects.deleted_at IS NULL AND projects.private = 0",
		"SELECT title AS text FROM pages WHERE workspace_id = $1 AND deleted_at IS NULL AND teamspace_id IS NOT NULL",
		"SELECT name AS text FROM projects WHERE workspace_id = $1 AND deleted_at IS NULL AND private = 0",
		"SELECT name || ' ' || topic AS text FROM chat_conversations WHERE workspace_id = $1 AND kind = 'public'",
		"SELECT users.display_name AS text FROM memberships JOIN users ON users.id = memberships.user_id " +
			"WHERE memberships.workspace_id = $1",
	}
	var texts []string
	read := func(sqlText string, args ...any) error {
		rows, err := s.db.Pool().QueryContext(ctx, sqlText, args...)
		if err != nil {
			return err
		}
		defer rows.Close()
		for rows.Next() {
			var text *string
			if err := rows.Scan(&text); err != nil {
				return err
			}
			if text != nil {
				texts = append(texts, *text)
			}
		}
		return rows.Err()
	}
	for _, sqlText := range sources {
		if err := read(sqlText, workspaceID); err != nil {
			slog.Debug("building the typo vocabulary failed", "error", err.Error())
			return nil
		}
	}
	return searchtext.VocabularyFromTexts(texts)
}

func count(results []sourceResult) int {
	total := 0
	for _, result := range results {
		total += len(result.found.Items)
	}
	return total
}

// merge adds the items of a looser tier that the stricter ones did not find. A looser tier's total also counts
// the items a stricter tier found, so the ones it repeats come off its total.
func merge(results, more []sourceResult) []sourceResult {
	seen := map[string]bool{}
	for _, result := range results {
		for _, ranked := range result.found.Items {
			seen[ranked.Item.key] = true
		}
	}
	for _, result := range more {
		kept := result.found.Items[:0:0]
		for _, ranked := range result.found.Items {
			if !seen[ranked.Item.key] {
				kept = append(kept, ranked)
			}
		}
		result.found.Total -= len(result.found.Items) - len(kept)
		result.found.Items = kept
		if len(kept) > 0 {
			results = append(results, result)
		}
	}
	return results
}

var sectionOrder = []SectionKind{SectionTasks, SectionDocs, SectionChat, SectionMail, SectionPeople}

func assemble(results []sourceResult, all bool, limit int, corrected *string, partial bool) Results {
	type bucket struct {
		items []searchindex.Ranked[Item]
		total int
		more  bool
	}
	bySection := map[SectionKind]*bucket{}
	for _, result := range results {
		entry := bySection[result.section]
		if entry == nil {
			entry = &bucket{}
			bySection[result.section] = entry
		}
		entry.total += result.found.Total
		entry.more = entry.more || result.found.Capped
		entry.items = append(entry.items, result.found.Items...)
	}
	for _, entry := range bySection {
		slices.SortStableFunc(entry.items, searchindex.Compare[Item])
	}
	// Top results: the best of every section, when good enough (every word matched).
	top := []Item{}
	if all {
		type candidate struct {
			section SectionKind
			ranked  searchindex.Ranked[Item]
		}
		var candidates []candidate
		for _, section := range sectionOrder {
			entry := bySection[section]
			if entry == nil {
				continue
			}
			for index, ranked := range entry.items {
				if index >= topLimit {
					break
				}
				if ranked.Score.Tier <= searchtext.TierAll {
					candidates = append(candidates, candidate{section, ranked})
				}
			}
		}
		slices.SortStableFunc(candidates, func(a, b candidate) int { return searchindex.Compare(a.ranked, b.ranked) })
		if len(candidates) > topLimit {
			candidates = candidates[:topLimit]
		}
		for _, picked := range candidates {
			entry := bySection[picked.section]
			for position, ranked := range entry.items {
				if ranked.Item.key == picked.ranked.Item.key {
					top = append(top, ranked.Item)
					entry.items = slices.Delete(entry.items, position, position+1)
					break
				}
			}
		}
	}
	sections := []Section{}
	for _, kind := range sectionOrder {
		entry := bySection[kind]
		if entry == nil {
			continue
		}
		shown := []Item{}
		for index, ranked := range entry.items {
			if index >= limit {
				break
			}
			shown = append(shown, ranked.Item)
		}
		if len(shown) == 0 {
			continue
		}
		total := uint32(min(entry.total, int(^uint32(0))))
		sections = append(sections, Section{Kind: kind, Total: total, More: entry.more, Items: shown})
	}
	return Results{Top: top, Sections: sections, Corrected: corrected, Partial: partial, Suggestions: []Suggestion{}}
}

func compareInt64(a, b int64) int {
	switch {
	case a < b:
		return -1
	case a > b:
		return 1
	}
	return 0
}
