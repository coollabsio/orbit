package live

import (
	"context"
	"encoding/json"

	"github.com/coollabsio/orbit/server/internal/platform/db"
	"github.com/coollabsio/orbit/server/internal/platform/id"
)

// BufferedEvents is how many events are kept for each workspace, for clients that reconnect.
const BufferedEvents = 1000

// Stored is a kept event.
type Stored struct {
	Seq        uint64
	Recipients Recipients
	Frame      string
}

// appendEvents numbers events after the newest of the workspace and keeps them. It returns the number of the
// last one; with no events, the newest number.
func appendEvents(ctx context.Context, database *db.Database, workspaceID id.ID, events []NewEvent) (uint64, error) {
	frames := make([]string, len(events))
	recipients := make([]string, len(events))
	for i, event := range events {
		eventJSON, err := Canonical(event.Event)
		if err != nil {
			return 0, err
		}
		frames[i] = string(eventJSON)
		r, err := json.Marshal(event.Recipients)
		if err != nil {
			return 0, err
		}
		recipients[i] = string(r)
	}
	tx, err := database.WorkspaceTransaction(ctx, workspaceID.String())
	if err != nil {
		return 0, err
	}
	defer tx.Rollback()
	var seq int64
	if err := tx.QueryRowContext(ctx,
		"SELECT CAST(COALESCE(MAX(seq), 0) AS BIGINT) FROM live_events WHERE workspace_id = $1",
		workspaceID).Scan(&seq); err != nil {
		return 0, err
	}
	if len(events) == 0 {
		return uint64(max(seq, 0)), nil
	}
	for i, event := range events {
		seq++
		frame := mustCanonical(map[string]any{"seq": seq, "topic": event.Topic, "event": json.RawMessage(frames[i])})
		if _, err := tx.ExecContext(ctx,
			"INSERT INTO live_events (workspace_id, seq, recipients_json, frame) VALUES ($1, $2, $3, $4)",
			workspaceID, seq, recipients[i], frame); err != nil {
			return 0, err
		}
	}
	if _, err := tx.ExecContext(ctx, "DELETE FROM live_events WHERE workspace_id = $1 AND seq <= $2",
		workspaceID, seq-BufferedEvents); err != nil {
		return 0, err
	}
	if err := tx.Commit(); err != nil {
		return 0, err
	}
	return uint64(max(seq, 0)), nil
}

// After is the events of a workspace after after, oldest first.
func After(ctx context.Context, q db.Querier, workspaceID id.ID, after uint64) ([]Stored, error) {
	rows, err := q.QueryContext(ctx,
		"SELECT seq, recipients_json, frame FROM live_events WHERE workspace_id = $1 AND seq > $2 ORDER BY seq",
		workspaceID, clampInt64(after))
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	var stored []Stored
	for rows.Next() {
		var (
			seq        int64
			recipients string
			event      Stored
		)
		if err := rows.Scan(&seq, &recipients, &event.Frame); err != nil {
			return nil, err
		}
		if err := json.Unmarshal([]byte(recipients), &event.Recipients); err != nil {
			return nil, err
		}
		event.Seq = uint64(max(seq, 0))
		stored = append(stored, event)
	}
	return stored, rows.Err()
}

// Range is the numbers of the oldest and the newest kept event of a workspace (0 and 0 with none).
func Range(ctx context.Context, q db.Querier, workspaceID id.ID) (oldest, newest uint64, err error) {
	var o, n int64
	err = q.QueryRowContext(ctx,
		"SELECT CAST(COALESCE(MIN(seq), 0) AS BIGINT) AS oldest, "+
			"CAST(COALESCE(MAX(seq), 0) AS BIGINT) AS newest FROM live_events WHERE workspace_id = $1",
		workspaceID).Scan(&o, &n)
	return uint64(max(o, 0)), uint64(max(n, 0)), err
}

// Epoch is the epoch of the event numbers: a restored database gets a new one (it rotates the co-editing
// generation), so a client cannot replay numbers that were given again.
func Epoch(ctx context.Context, q db.Querier) (string, error) {
	var epoch string
	err := q.QueryRowContext(ctx, "SELECT generation FROM page_collab_meta WHERE id = 1").Scan(&epoch)
	return epoch, err
}

func clampInt64(v uint64) int64 {
	if v > 1<<63-1 {
		return 1<<63 - 1
	}
	return int64(v)
}
