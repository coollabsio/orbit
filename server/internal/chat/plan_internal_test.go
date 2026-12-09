package chat

import (
	"context"
	"regexp"
	"strconv"
	"strings"
	"testing"

	"github.com/coollabsio/orbit/server/internal/platform/db"
	"github.com/coollabsio/orbit/server/internal/platform/id"
	"github.com/coollabsio/orbit/server/internal/testdb"
)

// lvPlan is the detail of each step of SQLite's plan for query, its parameters bound to "x".
func lvPlan(t *testing.T, database *db.Database, query string) []string {
	t.Helper()
	params := 0
	for _, match := range regexp.MustCompile(`\$(\d+)`).FindAllStringSubmatch(query, -1) {
		if n, _ := strconv.Atoi(match[1]); n > params {
			params = n
		}
	}
	args := make([]any, params)
	for i := range args {
		args[i] = "x"
	}
	rows, err := database.Pool().QueryContext(context.Background(), "EXPLAIN QUERY PLAN "+query, args...)
	if err != nil {
		t.Fatalf("%s: %v", query, err)
	}
	defer rows.Close()
	var steps []string
	for rows.Next() {
		var node, parent, unused int64
		var detail string
		if err := rows.Scan(&node, &parent, &unused, &detail); err != nil {
			t.Fatal(err)
		}
		steps = append(steps, detail)
	}
	if err := rows.Err(); err != nil {
		t.Fatal(err)
	}
	return steps
}

// Every list and count that runs for each page or each click must be a range read on its index: no table scan
// and no sort, however many messages there are.
func TestLvMessageQueriesReadOneIndexWithoutAScanOrASort(t *testing.T) {
	// EXPLAIN QUERY PLAN and its output format are SQLite's.
	database := testdb.Sqlite(t)
	main := scope{key: id.New()}
	thread := scope{thread: true, key: id.New()}
	conversation := "USING INDEX chat_messages_conversation (conversation_id=?"
	replies := "USING INDEX chat_messages_thread (thread_root_id=?"
	for _, c := range []struct{ name, sql, index string }{
		{"newest page", olderSQL(main, false), conversation},
		{"older page", olderSQL(main, true), conversation},
		{"newer page", newerSQL(main, false), conversation},
		{"thread, newest page", olderSQL(thread, false), replies},
		{"thread, older page", olderSQL(thread, true), replies},
		{"thread, newer page", newerSQL(thread, true), replies},
		{"threads of a conversation", threadsSQL(), "USING INDEX chat_messages_threads (conversation_id=?"},
		{"pins", pinsSQL(), "USING INDEX chat_messages_pins (conversation_id=?"},
		{"newest main-list id", newestMainSQL, conversation},
		{"unread count", unreadCountSQL(true), conversation},
		{"mention count", mentionCountSQL(true),
			"USING INDEX chat_message_mentions_user (user_id=? AND conversation_id=? AND message_id>?"},
	} {
		steps := lvPlan(t, database, c.sql)
		uses := false
		for _, step := range steps {
			uses = uses || strings.Contains(step, c.index)
			if strings.HasPrefix(step, "SCAN") || strings.Contains(step, "TEMP B-TREE") {
				t.Errorf("%s scans or sorts: %q", c.name, steps)
			}
		}
		if !uses {
			t.Errorf("%s does not use its index: %q", c.name, steps)
		}
	}
}
