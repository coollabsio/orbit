// Task search on the unified indexes `search_tasks` and `search_task_comments` (migration 20261202205014):
// titles and descriptions, and comments, of live tasks in projects the caller sees. An identifier (`ENG-12`,
// any case) or a number (`#12`, `12`) also finds its task, as an exact match. Saved views and the task list's
// `search` keep their own `text contains` rule (taskfilter); this is the search of ⌘K, the pickers and the
// quick search.

package tasks

import (
	"context"
	"math"
	"strconv"
	"strings"

	"github.com/coollabsio/orbit/server/internal/access"
	"github.com/coollabsio/orbit/server/internal/platform/db"
	"github.com/coollabsio/orbit/server/internal/platform/id"
	"github.com/coollabsio/orbit/server/internal/platform/searchtext"
	"github.com/coollabsio/orbit/server/internal/searchindex"
	"github.com/coollabsio/orbit/server/internal/taskfilter"
)

const (
	searchSnippetWords = 24
	searchRescore      = 3
	// searchBodyChars is the description text a result reads for its snippet and tier.
	searchBodyChars = 50_000
)

// TaskHit is a task that matched.
type TaskHit struct {
	ID          id.ID  `json:"id"`
	ProjectID   id.ID  `json:"project_id"`
	ProjectKey  string `json:"project_key"`
	ProjectName string `json:"project_name"`
	// Number is the task's number in its project (`ENG-12`); null for an older task without one.
	Number          *int64                  `json:"number"`
	Title           string                  `json:"title"`
	StatusID        id.ID                   `json:"status_id"`
	TitleHighlights []searchindex.TextRange `json:"title_highlights"`
	// Snippet is description text around the match; empty when only the title or ID matched.
	Snippet           string                  `json:"snippet"`
	SnippetHighlights []searchindex.TextRange `json:"snippet_highlights"`
	UpdatedAt         int64                   `json:"updated_at"`
}

// TaskCommentHit is a task comment that matched.
type TaskCommentHit struct {
	CommentID         id.ID                   `json:"comment_id"`
	TaskID            id.ID                   `json:"task_id"`
	ProjectID         id.ID                   `json:"project_id"`
	ProjectKey        string                  `json:"project_key"`
	Number            *int64                  `json:"number"`
	TaskTitle         string                  `json:"task_title"`
	AuthorID          *id.ID                  `json:"author_id"`
	Snippet           string                  `json:"snippet"`
	SnippetHighlights []searchindex.TextRange `json:"snippet_highlights"`
	CreatedAt         int64                   `json:"created_at"`
}

// taskSearchFilters is where a task query keeps the values filters compare.
var taskSearchFilters = searchindex.Columns{
	Author:  "tasks.creator_id",
	Project: "tasks.project_id",
	Created: "tasks.created_at",
	Task:    "tasks.id",
}

const taskSearchColumns = "tasks.id AS id, tasks.project_id AS project_id, projects.project_key AS project_key, " +
	"projects.name AS project_name, tasks.number AS number, tasks.title AS title, " +
	"tasks.status_id AS status_id, tasks.updated_at AS updated_at"

// pushVisible appends: the task is live, in a live project of the workspace that the caller sees.
func pushVisible(sql *db.SqlBuilder, workspaceID id.ID, scope access.Scope) {
	sql.Push(" AND tasks.workspace_id = ").PushBind(workspaceID.String()).
		Push(" AND tasks.deleted_at IS NULL AND projects.deleted_at IS NULL AND " + scope.Project("tasks.project_id"))
}

// taskSearchRow is a row of taskSearchColumns, with the extra columns a query selects.
type taskSearchRow struct {
	id, projectID, statusID id.ID
	projectKey, projectName string
	number                  *int64
	title                   string
	updatedAt               int64
	body                    string
	rank                    float64
	total                   int64
	// identified is how many of the total an identifier or number also found.
	identified int64
}

// Which extra columns a task search query selects after taskSearchColumns.
const (
	withBody = 1 << iota
	withRank
	withTotal
)

// queryTaskRows runs sql and scans taskSearchColumns plus the extra columns, in the order body, rank, total
// (withTotal scans total and identified, see pushIdentified).
func (s *Store) queryTaskRows(ctx context.Context, sql *db.SqlBuilder, extra int) ([]taskSearchRow, error) {
	rows, err := s.db.Pool().QueryContext(ctx, sql.SQL(), sql.Args()...)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	var out []taskSearchRow
	for rows.Next() {
		var row taskSearchRow
		dest := []any{&row.id, &row.projectID, &row.projectKey, &row.projectName, &row.number, &row.title,
			&row.statusID, &row.updatedAt}
		if extra&withBody != 0 {
			dest = append(dest, &row.body)
		}
		if extra&withRank != 0 {
			dest = append(dest, &row.rank)
		}
		if extra&withTotal != 0 {
			dest = append(dest, &row.total, &row.identified)
		}
		if err := rows.Scan(dest...); err != nil {
			return nil, err
		}
		out = append(out, row)
	}
	return out, rows.Err()
}

// pushIdentified appends the window column that counts the rows whose column is in ids (the identifier hits):
// the total then counts them once.
func pushIdentified(sql *db.SqlBuilder, column string, ids []id.ID) {
	if len(ids) == 0 {
		sql.Push("CAST(0 AS BIGINT)")
		return
	}
	sql.Push("CAST(SUM(CASE WHEN " + column + " IN (")
	list := sql.Separated(", ")
	for _, taskID := range ids {
		list.PushBind(taskID.String())
	}
	sql.Push(") THEN 1 ELSE 0 END) OVER () AS BIGINT)")
}

func taskHit(row taskSearchRow, query searchtext.Query, body string) TaskHit {
	snippet, ranges := "", []searchtext.Range(nil)
	if len(searchtext.Highlight(body, query)) > 0 {
		snippet, ranges = searchtext.Snippet(body, query, searchSnippetWords)
	}
	return TaskHit{
		ID:                row.id,
		ProjectID:         row.projectID,
		ProjectKey:        row.projectKey,
		ProjectName:       row.projectName,
		Number:            row.number,
		Title:             row.title,
		StatusID:          row.statusID,
		TitleHighlights:   searchindex.TextRanges(searchtext.Highlight(row.title, query)),
		Snippet:           snippet,
		SnippetHighlights: searchindex.TextRanges(ranges),
		UpdatedAt:         row.updatedAt,
	}
}

// searchScope is the caller's project scope (access.ErrNotFound when the caller is no member).
func (s *Store) searchScope(ctx context.Context, workspaceID, actorID id.ID) (access.Scope, error) {
	actor, err := access.Require(ctx, s.db.Pool(), workspaceID, actorID)
	if err != nil {
		return access.Scope{}, err
	}
	return access.ScopeOf(actor), nil
}

// SearchTasksRanked is the tasks matching query in mode, best first, at most limit: an identifier or number
// first, then title and description matches. Before the index is filled, the older text filter answers the
// strict mode.
func (s *Store) SearchTasksRanked(ctx context.Context, workspaceID, actorID id.ID, query searchtext.Query,
	filters *searchindex.Filters, mode searchtext.Mode, corrected bool, limit int) (searchindex.Found[TaskHit], error) {
	if filters == nil {
		filters = &searchindex.Filters{}
	}
	scope, err := s.searchScope(ctx, workspaceID, actorID)
	if err != nil {
		return searchindex.Found[TaskHit]{}, err
	}
	var items []searchindex.Ranked[TaskHit]
	seen := map[id.ID]bool{}
	// identified is the identifier hits: the total counts the text matches without them, then adds them.
	var identified []id.ID
	if !corrected {
		hits, err := s.tasksByIdentifier(ctx, workspaceID, scope, query, filters)
		if err != nil {
			return searchindex.Found[TaskHit]{}, err
		}
		for _, hit := range hits {
			seen[hit.ID] = true
			identified = append(identified, hit.ID)
			items = append(items, searchindex.Ranked[TaskHit]{
				Score: searchtext.Score{Tier: searchtext.TierExact, Matched: len(query.Terms),
					Exact: len(query.Terms)},
				Rank:      -math.MaxFloat64,
				UpdatedAt: hit.UpdatedAt,
				Item:      hit,
			})
		}
	}
	backend := s.db.Backend()
	pool := s.db.Pool()
	filled, err := searchindex.Filled(ctx, pool, searchindex.Tasks.Source)
	if err != nil {
		return searchindex.Found[TaskHit]{}, err
	}
	expression, hasExpression := searchindex.Tasks.Expression(backend, query, mode)
	var candidates []taskSearchRow
	total := 0
	switch {
	case hasExpression && filled:
		cands, err := searchindex.Tasks.Candidates(ctx, pool, backend, workspaceID, expression)
		if err != nil {
			return searchindex.Found[TaskHit]{}, err
		}
		for {
			sql := db.NewSqlBuilder("SELECT c.*, COUNT(*) OVER () AS total, ")
			pushIdentified(sql, "c.id", identified)
			sql.Push(" AS identified FROM (SELECT " + taskSearchColumns +
				", substr(tasks.description, 1, " + strconv.Itoa(searchBodyChars) + ") AS body, ")
			searchindex.Tasks.PushRank(sql, backend, expression)
			sql.Push(" AS rank FROM search_tasks " +
				"JOIN search_rows ON search_rows.id = search_tasks.rowid AND search_rows.kind = 'task' " +
				"JOIN tasks ON tasks.id = search_rows.item_id " +
				"JOIN projects ON projects.id = tasks.project_id WHERE ")
			searchindex.Tasks.PushMatch(sql, backend, workspaceID, expression, cands)
			pushVisible(sql, workspaceID, scope)
			filters.Push(sql, taskSearchFilters)
			sql.Push(" ORDER BY search_tasks.rowid DESC LIMIT " + strconv.Itoa(searchindex.CAP) +
				") c ORDER BY c.rank, c.updated_at DESC LIMIT ").PushBind(int64(limit * searchRescore))
			rows, err := s.queryTaskRows(ctx, sql, withBody|withRank|withTotal)
			if err != nil {
				return searchindex.Found[TaskHit]{}, err
			}
			found, overlap := 0, 0
			if len(rows) > 0 {
				found, overlap = int(rows[0].total), int(rows[0].identified)
			}
			if cands.CutShort(found) {
				cands = searchindex.Candidates{Kind: searchindex.AllMatches}
				continue
			}
			candidates, total = rows, found-overlap
			break
		}
	case hasExpression && !filled && mode == searchtext.ModeAll && !corrected:
		// The older rule: the text as one phrase in the title or description.
		pattern := "%" + taskfilter.EscapeLike(strings.ToLower(query.Text)) + "%"
		sql := db.NewSqlBuilder("SELECT " + taskSearchColumns + ", substr(tasks.description, 1, " +
			strconv.Itoa(searchBodyChars) + ") AS body, CAST(0 AS DOUBLE PRECISION) AS rank, " +
			// every visible match, counted before the LIMIT (as the filled path counts)
			"COUNT(*) OVER () AS total, ")
		pushIdentified(sql, "tasks.id", identified)
		sql.Push(" AS identified FROM tasks " +
			"JOIN projects ON projects.id = tasks.project_id WHERE (lower(tasks.title) LIKE ")
		sql.PushBind(pattern).Push(` ESCAPE '\' OR lower(tasks.description) LIKE `).PushBind(pattern).
			Push(` ESCAPE '\')`)
		pushVisible(sql, workspaceID, scope)
		filters.Push(sql, taskSearchFilters)
		sql.Push(" ORDER BY tasks.updated_at DESC LIMIT ").PushBind(int64(limit * searchRescore))
		rows, err := s.queryTaskRows(ctx, sql, withBody|withRank|withTotal)
		if err != nil {
			return searchindex.Found[TaskHit]{}, err
		}
		candidates = rows
		if len(rows) > 0 {
			total = int(rows[0].total - rows[0].identified)
		}
	case !hasExpression && !filters.IsEmpty() && mode == searchtext.ModeAll && !corrected:
		// Filters without words: the newest tasks that pass them.
		sql := db.NewSqlBuilder("SELECT " + taskSearchColumns + ", '' AS body, CAST(0 AS DOUBLE PRECISION) AS rank " +
			"FROM tasks JOIN projects ON projects.id = tasks.project_id WHERE 1 = 1")
		pushVisible(sql, workspaceID, scope)
		filters.Push(sql, taskSearchFilters)
		sql.Push(" ORDER BY tasks.updated_at DESC LIMIT ").PushBind(int64(searchindex.CAP))
		rows, err := s.queryTaskRows(ctx, sql, withBody|withRank)
		if err != nil {
			return searchindex.Found[TaskHit]{}, err
		}
		for _, row := range rows {
			if !seen[row.id] {
				total++
			}
		}
		if len(rows) > limit*searchRescore {
			rows = rows[:limit*searchRescore]
		}
		candidates = rows
	}
	for _, row := range candidates {
		hit := taskHit(row, query, row.body)
		if seen[hit.ID] {
			continue
		}
		seen[hit.ID] = true
		items = append(items, searchindex.Ranked[TaskHit]{
			Score:     searchtext.Rank(query, hit.Title, []string{row.body}, corrected),
			Rank:      row.rank,
			UpdatedAt: hit.UpdatedAt,
			Item:      hit,
		})
	}
	total += len(identified)
	return searchindex.Finish(items, total, limit), nil
}

// tasksByIdentifier is the task an identifier (`ENG-12`) names, or the tasks a number (`#12`, `12`) names.
func (s *Store) tasksByIdentifier(ctx context.Context, workspaceID id.ID, scope access.Scope,
	query searchtext.Query, filters *searchindex.Filters) ([]TaskHit, error) {
	text := strings.TrimSpace(query.Text)
	sql := db.NewSqlBuilder("SELECT " + taskSearchColumns + ", '' AS body FROM tasks " +
		"JOIN projects ON projects.id = tasks.project_id WHERE ")
	if key, number, ok := ParseTaskIdentifier(text); ok {
		sql.Push("projects.project_key = ").PushBind(key).Push(" AND tasks.number = ").PushBind(number)
	} else if number, err := strconv.ParseInt(strings.TrimPrefix(text, "#"), 10, 64); err == nil && number > 0 {
		sql.Push("tasks.number = ").PushBind(number)
	} else {
		return []TaskHit{}, nil
	}
	pushVisible(sql, workspaceID, scope)
	filters.Push(sql, taskSearchFilters)
	sql.Push(" ORDER BY tasks.updated_at DESC LIMIT 8")
	rows, err := s.queryTaskRows(ctx, sql, withBody)
	if err != nil {
		return nil, err
	}
	hits := make([]TaskHit, 0, len(rows))
	for _, row := range rows {
		hits = append(hits, taskHit(row, query, ""))
	}
	return hits, nil
}

// TasksByIDs is the live tasks of ids the caller sees now (recent items).
func (s *Store) TasksByIDs(ctx context.Context, workspaceID, actorID id.ID, ids []id.ID) ([]TaskHit, error) {
	if len(ids) == 0 {
		return []TaskHit{}, nil
	}
	scope, err := s.searchScope(ctx, workspaceID, actorID)
	if err != nil {
		return nil, err
	}
	sql := db.NewSqlBuilder("SELECT " + taskSearchColumns +
		" FROM tasks JOIN projects ON projects.id = tasks.project_id WHERE tasks.id IN (")
	list := sql.Separated(", ")
	for _, taskID := range ids {
		list.PushBind(taskID.String())
	}
	sql.Push(")")
	pushVisible(sql, workspaceID, scope)
	rows, err := s.queryTaskRows(ctx, sql, 0)
	if err != nil {
		return nil, err
	}
	hits := make([]TaskHit, 0, len(rows))
	for _, row := range rows {
		hits = append(hits, taskHit(row, searchtext.Query{}, ""))
	}
	return hits, nil
}

// SearchTaskComments is the comments of live tasks the caller sees that match query, best first.
func (s *Store) SearchTaskComments(ctx context.Context, workspaceID, actorID id.ID, query searchtext.Query,
	filters *searchindex.Filters, mode searchtext.Mode, corrected bool,
	limit int) (searchindex.Found[TaskCommentHit], error) {
	if filters == nil {
		filters = &searchindex.Filters{}
	}
	scope, err := s.searchScope(ctx, workspaceID, actorID)
	if err != nil {
		return searchindex.Found[TaskCommentHit]{}, err
	}
	pool := s.db.Pool()
	filled, err := searchindex.Filled(ctx, pool, searchindex.TaskComments.Source)
	if err != nil || !filled {
		return searchindex.Found[TaskCommentHit]{}, err
	}
	backend := s.db.Backend()
	expression, ok := searchindex.TaskComments.Expression(backend, query, mode)
	if !ok {
		return searchindex.Found[TaskCommentHit]{}, nil
	}
	cands, err := searchindex.TaskComments.Candidates(ctx, pool, backend, workspaceID, expression)
	if err != nil {
		return searchindex.Found[TaskCommentHit]{}, err
	}
	type commentRow struct {
		hit  TaskCommentHit
		body string
		rank float64
	}
	var rows []commentRow
	var total int64
	for {
		sql := db.NewSqlBuilder("SELECT c.*, COUNT(*) OVER () AS total FROM (SELECT task_comments.id AS comment_id, " +
			"task_comments.author_id AS author_id, task_comments.body AS body, " +
			"task_comments.created_at AS created_at, tasks.id AS task_id, tasks.project_id AS project_id, " +
			"projects.project_key AS project_key, tasks.number AS number, tasks.title AS task_title, ")
		searchindex.TaskComments.PushRank(sql, backend, expression)
		sql.Push(" AS rank FROM search_task_comments " +
			"JOIN search_rows ON search_rows.id = search_task_comments.rowid AND search_rows.kind = 'task_comment' " +
			"JOIN task_comments ON task_comments.id = search_rows.item_id " +
			"JOIN tasks ON tasks.id = task_comments.task_id " +
			"JOIN projects ON projects.id = tasks.project_id WHERE ")
		searchindex.TaskComments.PushMatch(sql, backend, workspaceID, expression, cands)
		pushVisible(sql, workspaceID, scope)
		filters.Push(sql, searchindex.Columns{
			Author:  "task_comments.author_id",
			Project: "tasks.project_id",
			Created: "task_comments.created_at",
		})
		sql.Push(" ORDER BY search_task_comments.rowid DESC LIMIT " + strconv.Itoa(searchindex.CAP) +
			") c ORDER BY c.rank, c.created_at DESC LIMIT ").PushBind(int64(limit * searchRescore))
		found, count, err := func() ([]commentRow, int64, error) {
			result, err := pool.QueryContext(ctx, sql.SQL(), sql.Args()...)
			if err != nil {
				return nil, 0, err
			}
			defer result.Close()
			var out []commentRow
			var count int64
			for result.Next() {
				var row commentRow
				if err := result.Scan(&row.hit.CommentID, &row.hit.AuthorID, &row.body, &row.hit.CreatedAt,
					&row.hit.TaskID, &row.hit.ProjectID, &row.hit.ProjectKey, &row.hit.Number, &row.hit.TaskTitle,
					&row.rank, &count); err != nil {
					return nil, 0, err
				}
				out = append(out, row)
			}
			return out, count, result.Err()
		}()
		if err != nil {
			return searchindex.Found[TaskCommentHit]{}, err
		}
		if cands.CutShort(int(count)) {
			cands = searchindex.Candidates{Kind: searchindex.AllMatches}
			continue
		}
		rows, total = found, count
		break
	}
	items := make([]searchindex.Ranked[TaskCommentHit], 0, len(rows))
	for _, row := range rows {
		snippet, ranges := searchtext.Snippet(row.body, query, searchSnippetWords)
		hit := row.hit
		hit.Snippet = snippet
		hit.SnippetHighlights = searchindex.TextRanges(ranges)
		items = append(items, searchindex.Ranked[TaskCommentHit]{
			Score:     searchtext.Rank(query, "", []string{row.body}, corrected),
			Rank:      row.rank,
			UpdatedAt: hit.CreatedAt,
			Item:      hit,
		})
	}
	return searchindex.Finish(items, int(total), limit), nil
}

// MatchingTaskIDs is the matching task ids, for the quick search: title, description and comments, every word
// (word forms, the last as a prefix). The order is the tasks' best first, then the tasks of matching comments,
// each id once, at most searchindex.CAP. complete is false when more matched than the ids hold (the newest
// matches of the workspace): a task missing from them may still match.
func (s *Store) MatchingTaskIDs(ctx context.Context, workspaceID, actorID id.ID,
	query searchtext.Query) (ids []id.ID, complete bool, err error) {
	found, err := s.SearchTasksRanked(ctx, workspaceID, actorID, query, &searchindex.Filters{}, searchtext.ModeAll,
		false, searchindex.CAP)
	if err != nil {
		return nil, false, err
	}
	comments, err := s.SearchTaskComments(ctx, workspaceID, actorID, query, &searchindex.Filters{},
		searchtext.ModeAll, false, searchindex.CAP)
	if err != nil {
		return nil, false, err
	}
	ids = []id.ID{}
	seen := map[id.ID]bool{}
	add := func(taskID id.ID) {
		if !seen[taskID] && len(ids) < searchindex.CAP {
			seen[taskID] = true
			ids = append(ids, taskID)
		}
	}
	for _, ranked := range found.Items {
		add(ranked.Item.ID)
	}
	for _, ranked := range comments.Items {
		add(ranked.Item.TaskID)
	}
	return ids, !found.Capped && !comments.Capped && len(ids) < searchindex.CAP, nil
}

// ProjectHit is a project whose name or key matched.
type ProjectHit struct {
	ID              id.ID                   `json:"id"`
	Name            string                  `json:"name"`
	ProjectKey      string                  `json:"project_key"`
	Color           string                  `json:"color"`
	Private         bool                    `json:"private"`
	TitleHighlights []searchindex.TextRange `json:"title_highlights"`
}

// PullHit is a GitHub pull request linked to a task the caller sees.
type PullHit struct {
	// Repository is `owner/repo`.
	Repository string `json:"repository"`
	Number     int64  `json:"number"`
	Title      string `json:"title"`
	URL        string `json:"url"`
	// State is `open`, `closed` or `merged`.
	State           string                  `json:"state"`
	TaskID          id.ID                   `json:"task_id"`
	TitleHighlights []searchindex.TextRange `json:"title_highlights"`
	UpdatedAt       int64                   `json:"updated_at"`
}

// SearchProjects is the live projects the caller sees, by name or key.
func (s *Store) SearchProjects(ctx context.Context, workspaceID, actorID id.ID, query searchtext.Query,
	mode searchtext.Mode, corrected bool, limit int) (searchindex.Found[ProjectHit], error) {
	scope, err := s.searchScope(ctx, workspaceID, actorID)
	if err != nil {
		return searchindex.Found[ProjectHit]{}, err
	}
	sql := db.NewSqlBuilder("SELECT projects.id AS id, projects.name AS name, projects.project_key AS project_key, " +
		"projects.color AS color, projects.private AS private, projects.updated_at AS updated_at " +
		"FROM projects WHERE projects.workspace_id = ")
	sql.PushBind(workspaceID.String()).
		Push(" AND projects.deleted_at IS NULL AND " + scope.Project("projects.id") + " AND ")
	searchindex.PushWordsLike(sql, []string{"projects.name", "projects.project_key"}, query, mode)
	// Every match up to CAP, not the first by name: the ranking below puts an exact name first before the cut.
	sql.Push(" ORDER BY projects.name LIMIT ").PushBind(int64(searchindex.CAP))
	items, err := scanSearchRows(ctx, s.db.Pool(), sql, func(scan func(dest ...any) error) (
		searchindex.Ranked[ProjectHit], error) {
		var hit ProjectHit
		var private, updatedAt int64
		if err := scan(&hit.ID, &hit.Name, &hit.ProjectKey, &hit.Color, &private, &updatedAt); err != nil {
			return searchindex.Ranked[ProjectHit]{}, err
		}
		hit.Private = private == 1
		hit.TitleHighlights = searchindex.TextRanges(searchtext.Highlight(hit.Name, query))
		return searchindex.Ranked[ProjectHit]{
			Score:     searchtext.Rank(query, hit.Name, []string{hit.ProjectKey}, corrected),
			UpdatedAt: updatedAt,
			Item:      hit,
		}, nil
	})
	if err != nil {
		return searchindex.Found[ProjectHit]{}, err
	}
	return searchindex.Finish(items, len(items), limit), nil
}

// SearchPulls is the pull requests linked to live tasks the caller sees, by title, repository or number
// (`#482`).
func (s *Store) SearchPulls(ctx context.Context, workspaceID, actorID id.ID, query searchtext.Query,
	mode searchtext.Mode, corrected bool, limit int) (searchindex.Found[PullHit], error) {
	scope, err := s.searchScope(ctx, workspaceID, actorID)
	if err != nil {
		return searchindex.Found[PullHit]{}, err
	}
	// A pull request linked to several tasks shows once: its newest visible link, chosen before the limit.
	sql := db.NewSqlBuilder("SELECT repository, number, title, url, state, task_id, updated_at FROM (" +
		"SELECT pull.repository AS repository, pull.pull_number AS number, pull.title AS title, " +
		"pull.url AS url, pull.state AS state, pull.task_id AS task_id, pull.updated_at AS updated_at, " +
		"ROW_NUMBER() OVER (PARTITION BY pull.repository, pull.pull_number " +
		"ORDER BY pull.updated_at DESC, pull.task_id) AS link_rank " +
		"FROM github_pull_links AS pull JOIN tasks ON tasks.id = pull.task_id " +
		"JOIN projects ON projects.id = tasks.project_id WHERE pull.workspace_id = ")
	sql.PushBind(workspaceID.String())
	pushVisible(sql, workspaceID, scope)
	sql.Push(" AND (")
	searchindex.PushWordsLike(sql, []string{"pull.title", "pull.repository"}, query, mode)
	text := strings.TrimSpace(query.Text)
	numberText := strings.TrimPrefix(text, "#")
	if number, err := strconv.ParseInt(numberText, 10, 64); err == nil {
		sql.Push(" OR pull.pull_number = ").PushBind(number)
	}
	sql.Push(")) p WHERE link_rank = 1 ORDER BY updated_at DESC LIMIT ").PushBind(int64(limit * 3))
	items, err := scanSearchRows(ctx, s.db.Pool(), sql, func(scan func(dest ...any) error) (
		searchindex.Ranked[PullHit], error) {
		var hit PullHit
		if err := scan(&hit.Repository, &hit.Number, &hit.Title, &hit.URL, &hit.State, &hit.TaskID,
			&hit.UpdatedAt); err != nil {
			return searchindex.Ranked[PullHit]{}, err
		}
		hit.TitleHighlights = searchindex.TextRanges(searchtext.Highlight(hit.Title, query))
		var score searchtext.Score
		if numberText == strconv.FormatInt(hit.Number, 10) {
			score = searchtext.Score{Tier: searchtext.TierExact, Matched: 1, Exact: 1}
		} else {
			score = searchtext.Rank(query, hit.Title, []string{hit.Repository}, corrected)
		}
		return searchindex.Ranked[PullHit]{Score: score, UpdatedAt: hit.UpdatedAt, Item: hit}, nil
	})
	if err != nil {
		return searchindex.Found[PullHit]{}, err
	}
	return searchindex.Finish(items, len(items), limit), nil
}

// scanSearchRows runs sql and converts each row with scan.
func scanSearchRows[T any](ctx context.Context, q db.Querier, sql *db.SqlBuilder,
	convert func(scan func(dest ...any) error) (searchindex.Ranked[T], error)) ([]searchindex.Ranked[T], error) {
	rows, err := q.QueryContext(ctx, sql.SQL(), sql.Args()...)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	items := []searchindex.Ranked[T]{}
	for rows.Next() {
		item, err := convert(rows.Scan)
		if err != nil {
			return nil, err
		}
		items = append(items, item)
	}
	return items, rows.Err()
}
