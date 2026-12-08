package databases

import (
	"context"
	"database/sql"

	"github.com/coollabsio/orbit/server/internal/platform/db"
	"github.com/coollabsio/orbit/server/internal/platform/id"
)

// Rows of a database keep sparse positions (spec 2026-11-24 section 4.3): a new or moved row takes a free position
// between its neighbours, so one write does not renumber the whole database.
const (
	// rowGap is the distance between rows that are spread: about 16 rows fit into one gap by halving it.
	rowGap = 65_536
	// minRespreadStep is the smallest distance a respread window leaves between its rows; the window grows until
	// it has room for that.
	minRespreadStep = 1_024
	positionBatch   = 200
)

// slot is a row at its wanted place in the list; placed when it has a position that may stay.
type slot struct {
	id       id.ID
	position int64
	placed   bool
}

// sparsePositions gives each slot a position so that the positions grow along the list. The longest run of placed
// slots already in order keeps its positions. Each other slot takes an evenly spaced position between its kept
// neighbours (the middle for one slot); a slot at an end goes rowGap past its neighbour. When a stretch has no room,
// it grows to a window around it, doubling on each side, until the window leaves minRespreadStep between its rows
// or reaches an end of the list. Only a list numbered without gaps (0..n) is spread whole.
func sparsePositions(slots []slot) []int64 {
	n := len(slots)
	positions := make([]int64, n)
	fixed := longestOrderedRun(slots)
	for i, s := range slots {
		positions[i] = s.position
	}
	for i := 0; i < n; {
		if fixed[i] {
			i++
			continue
		}
		start, end := i, i
		for end+1 < n && !fixed[end+1] {
			end++
		}
		for width := 0; ; width = max(1, width*2) {
			if width > 0 {
				start, end = max(0, start-width), min(n-1, end+width)
				for start > 0 && !fixed[start-1] {
					start--
				}
				for end < n-1 && !fixed[end+1] {
					end++
				}
			}
			minStep := int64(1)
			if width > 0 {
				minStep = minRespreadStep
			}
			if spread(positions, start, end, minStep) {
				break
			}
		}
		for j := start; j <= end; j++ {
			fixed[j] = true
		}
		i = end + 1
	}
	return positions
}

// spread sets evenly spaced positions for start..end between the positions just outside it (an end of the list is
// open), and reports false when that leaves less than minStep between them.
func spread(positions []int64, start, end int, minStep int64) bool {
	count := int64(end - start + 1)
	switch {
	case start == 0 && end == len(positions)-1:
		for j := start; j <= end; j++ {
			positions[j] = int64(j) * rowGap
		}
	case start == 0:
		high := positions[end+1]
		for j := start; j <= end; j++ {
			positions[j] = high - int64(end-j+1)*rowGap
		}
	case end == len(positions)-1:
		low := positions[start-1]
		for j := start; j <= end; j++ {
			positions[j] = low + int64(j-start+1)*rowGap
		}
	default:
		low, high := positions[start-1], positions[end+1]
		step := (high - low) / (count + 1)
		if step < minStep {
			return false
		}
		for j := start; j <= end; j++ {
			positions[j] = low + int64(j-start+1)*step
		}
	}
	return true
}

// longestOrderedRun marks the longest run of placed slots whose positions strictly grow along the list.
func longestOrderedRun(slots []slot) []bool {
	var tails []int // tails[k]: index of the smallest last position of a run of length k+1
	previous := make([]int, len(slots))
	for i, s := range slots {
		previous[i] = -1
		if !s.placed {
			continue
		}
		low, high := 0, len(tails)
		for low < high {
			middle := (low + high) / 2
			if slots[tails[middle]].position < s.position {
				low = middle + 1
			} else {
				high = middle
			}
		}
		if low > 0 {
			previous[i] = tails[low-1]
		}
		if low == len(tails) {
			tails = append(tails, i)
		} else {
			tails[low] = i
		}
	}
	kept := make([]bool, len(slots))
	if len(tails) > 0 {
		for i := tails[len(tails)-1]; i >= 0; i = previous[i] {
			kept[i] = true
		}
	}
	return kept
}

// rowSlots is the live rows of a database in space (without templates and without exclude), in order.
func rowSlots(ctx context.Context, tx *sql.Tx, workspaceID id.ID, space pageSpace, databaseID,
	exclude id.ID) ([]slot, error) {
	// The NULL side of the space is written as IS NULL, so Postgres reads the (…, parent_id, position, id) index.
	args := []any{workspaceID, databaseID, exclude}
	where := "workspace_id = $1 AND parent_id = $2 AND deleted_at IS NULL AND id <> $3"
	if space.teamspace != nil {
		where += " AND teamspace_id = $4 AND owner_id IS NULL"
		args = append(args, *space.teamspace)
	} else {
		where += " AND teamspace_id IS NULL AND owner_id = $4"
		args = append(args, *space.owner)
	}
	var out []slot
	err := each(ctx, tx, "SELECT id, position FROM pages WHERE "+where+" AND "+notTemplate+" ORDER BY position, id",
		args, func(rows *sql.Rows) error {
			s := slot{placed: true}
			if err := rows.Scan(&s.id, &s.position); err != nil {
				return err
			}
			out = append(out, s)
			return nil
		})
	return out, err
}

// placeRow finds rowID's place among the other rows of its database and space, writes the positions of the rows
// that must make room (none while the gap has room), and returns rowID's position; the caller writes that one.
func placeRow(ctx context.Context, tx *sql.Tx, workspaceID id.ID, space pageSpace, databaseID, rowID id.ID,
	placement RowPlacement) (int64, error) {
	rows, err := rowSlots(ctx, tx, workspaceID, space, databaseID, rowID)
	if err != nil {
		return 0, err
	}
	index, err := placementIndex(rows, placement)
	if err != nil {
		return 0, err
	}
	rows = append(rows[:index], append([]slot{{id: rowID}}, rows[index:]...)...)
	positions := sparsePositions(rows)
	if err := writePositions(ctx, tx, rows, positions, rowID); err != nil {
		return 0, err
	}
	return positions[index], nil
}

// PlaceRows gives the pages ids, rows of databaseID in this order, positions in that order (sparsePositions): a
// page keeps its position when it can, so a list with one page put in or taken out writes about one page. moved
// (or the zero id) takes a new position whatever its current one.
func PlaceRows(ctx context.Context, tx *sql.Tx, databaseID id.ID, ids []id.ID, moved id.ID) error {
	current := map[id.ID]int64{}
	if err := each(ctx, tx, "SELECT id, position FROM pages WHERE parent_id = $1", []any{databaseID},
		func(rows *sql.Rows) error {
			var pageID id.ID
			var position int64
			if err := rows.Scan(&pageID, &position); err != nil {
				return err
			}
			current[pageID] = position
			return nil
		}); err != nil {
		return err
	}
	slots := make([]slot, len(ids))
	for i, pageID := range ids {
		position, placed := current[pageID]
		slots[i] = slot{id: pageID, position: position, placed: placed && pageID != moved}
	}
	return writePositions(ctx, tx, slots, sparsePositions(slots), id.ID{})
}

// writePositions writes the positions that changed, positionBatch rows per statement; skip is written by the caller.
func writePositions(ctx context.Context, tx *sql.Tx, slots []slot, positions []int64, skip id.ID) error {
	var changed []int
	for i, s := range slots {
		if s.id != skip && (!s.placed || s.position != positions[i]) {
			changed = append(changed, i)
		}
	}
	for start := 0; start < len(changed); start += positionBatch {
		batch := changed[start:min(start+positionBatch, len(changed))]
		query := db.NewSqlBuilder("UPDATE pages SET position = CASE id")
		for _, i := range batch {
			query.Push(" WHEN ").PushBind(slots[i].id).Push(" THEN CAST(").PushBind(positions[i]).Push(" AS BIGINT)")
		}
		query.Push(" END WHERE id IN (")
		list := query.Separated(", ")
		for _, i := range batch {
			list.PushBind(slots[i].id)
		}
		query.Push(")")
		if _, err := tx.ExecContext(ctx, query.SQL(), query.Args()...); err != nil {
			return err
		}
	}
	return nil
}
