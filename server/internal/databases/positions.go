package databases

import (
	"context"
	"database/sql"
	"math"
	"slices"
	"strconv"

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

// rowSpace is the live rows of a database in one space (without templates and without exclude).
type rowSpace struct {
	where string
	args  []any
}

func newRowSpace(workspaceID id.ID, space pageSpace, databaseID, exclude id.ID) rowSpace {
	// The NULL side of the space is written as IS NULL, so Postgres reads the (…, parent_id, position, id) index.
	r := rowSpace{where: "workspace_id = $1 AND parent_id = $2 AND deleted_at IS NULL AND id <> $3",
		args: []any{workspaceID, databaseID, exclude}}
	if space.teamspace != nil {
		r.where += " AND teamspace_id = $4 AND owner_id IS NULL"
		r.args = append(r.args, *space.teamspace)
	} else {
		r.where += " AND teamspace_id IS NULL AND owner_id = $4"
		r.args = append(r.args, *space.owner)
	}
	r.where += " AND " + notTemplate
	return r
}

// read is up to limit rows past from in manual order (descending: before it), nearest first; nil from starts at
// that end of the list. One read of the pages_workspace_parent_position index.
func (r rowSpace) read(ctx context.Context, tx *sql.Tx, from *slot, descending bool, limit int) ([]slot, error) {
	query, order := "SELECT id, position FROM pages WHERE "+r.where, " ORDER BY position, id"
	args := slices.Clone(r.args)
	if descending {
		order = " ORDER BY position DESC, id DESC"
	}
	if from != nil {
		compare := ">"
		if descending {
			compare = "<"
		}
		query += " AND (position, id) " + compare + " ($5, $6)"
		args = append(args, from.position, from.id)
	}
	query += order + " LIMIT " + strconv.Itoa(limit)
	var out []slot
	err := each(ctx, tx, query, args, func(rows *sql.Rows) error {
		s := slot{placed: true}
		if err := rows.Scan(&s.id, &s.position); err != nil {
			return err
		}
		out = append(out, s)
		return nil
	})
	return out, err
}

// rowSlots is every row of the space, in order.
func rowSlots(ctx context.Context, tx *sql.Tx, workspaceID id.ID, space pageSpace, databaseID,
	exclude id.ID) ([]slot, error) {
	return newRowSpace(workspaceID, space, databaseID, exclude).read(ctx, tx, nil, false, math.MaxInt32)
}

// rowSide is the rows on one side of a new row's place, nearest first, read a few at a time.
type rowSide struct {
	rows []slot
	// The rows reach that end of the list.
	ended bool
	more  func(from *slot, limit int) ([]slot, error)
}

// reach reads rows until the side holds n of them or ends.
func (s *rowSide) reach(n int) error {
	for !s.ended && len(s.rows) < n {
		var from *slot
		if len(s.rows) > 0 {
			from = &s.rows[len(s.rows)-1]
		}
		limit := n - len(s.rows)
		more, err := s.more(from, limit)
		if err != nil {
			return err
		}
		s.rows = append(s.rows, more...)
		s.ended = len(more) < limit
	}
	return nil
}

// strictlyApart: positions of rows (nearest first) move away from the place on every step.
func strictlyApart(rows []slot, descending bool) bool {
	for i := 1; i < len(rows); i++ {
		if descending && rows[i].position >= rows[i-1].position ||
			!descending && rows[i].position <= rows[i-1].position {
			return false
		}
	}
	return true
}

// placeBetween is sparsePositions for a new row put between before and after, reading only the rows it needs: the
// neighbours while their gap has room, else the window that sparsePositions grows, plus one row past each end of
// it. It returns the rows whose positions it set (the new row at at) and their positions. ok is false when two of
// the rows it read share a position: sparsePositions keeps only one of them, so the caller places the row among
// the whole list.
func placeBetween(before, after *rowSide, newRow slot) (window []slot, positions []int64, at int, ok bool,
	err error) {
	for width := 0; ; width = max(1, width*2) {
		// Rows of each side inside the window: 0, 1, 3, 7, …, as sparsePositions grows it.
		inside := max(0, 2*width-1)
		if err := before.reach(inside + 2); err != nil {
			return nil, nil, 0, false, err
		}
		if err := after.reach(inside + 2); err != nil {
			return nil, nil, 0, false, err
		}
		if !strictlyApart(before.rows, true) || !strictlyApart(after.rows, false) ||
			len(before.rows) > 0 && len(after.rows) > 0 && before.rows[0].position >= after.rows[0].position {
			return nil, nil, 0, false, nil
		}
		var local []slot
		start, end := 0, 0
		if len(before.rows) > inside {
			local, start = append(local, before.rows[inside]), 1
		}
		for i := min(inside, len(before.rows)) - 1; i >= 0; i-- {
			local = append(local, before.rows[i])
		}
		at = len(local)
		local = append(local, newRow)
		local = append(local, after.rows[:min(inside, len(after.rows))]...)
		end = len(local) - 1
		if len(after.rows) > inside {
			local = append(local, after.rows[inside])
		}
		positions = make([]int64, len(local))
		for i, s := range local {
			positions[i] = s.position
		}
		minStep := int64(1)
		if width > 0 {
			minStep = minRespreadStep
		}
		if spread(positions, start, end, minStep) {
			return local[start : end+1], positions[start : end+1], at - start, true, nil
		}
	}
}

// placeRow finds rowID's place among the other rows of its database and space, writes the positions of the rows
// that must make room (none while the gap has room), and returns rowID's position; the caller writes that one.
// It reads the neighbours of the place by the pages_workspace_parent_position index, and more rows only while
// the gap has no room, so a placement reads a few rows of a large database.
func placeRow(ctx context.Context, tx *sql.Tx, workspaceID id.ID, space pageSpace, databaseID, rowID id.ID,
	placement RowPlacement) (int64, error) {
	rows := newRowSpace(workspaceID, space, databaseID, rowID)
	side := func(descending bool) *rowSide {
		return &rowSide{more: func(from *slot, limit int) ([]slot, error) {
			return rows.read(ctx, tx, from, descending, limit)
		}}
	}
	before, after := side(true), side(false)
	switch {
	case placement.First:
		before.ended = true
	case placement.After != nil:
		var anchor slot
		err := tx.QueryRowContext(ctx, "SELECT id, position FROM pages WHERE id = $5 AND "+rows.where,
			append(slices.Clone(rows.args), *placement.After)...).Scan(&anchor.id, &anchor.position)
		if isNoRows(err) {
			return 0, fieldError("after_row_id")
		}
		if err != nil {
			return 0, err
		}
		anchor.placed = true
		before.rows = []slot{anchor}
		after.rows, after.more = nil, func(from *slot, limit int) ([]slot, error) {
			if from == nil {
				from = &anchor
			}
			return rows.read(ctx, tx, from, false, limit)
		}
	default:
		after.ended = true
	}
	window, positions, at, ok, err := placeBetween(before, after, slot{id: rowID})
	if err != nil {
		return 0, err
	}
	if !ok {
		return placeAmongAll(ctx, tx, workspaceID, space, databaseID, rowID, placement)
	}
	if err := writePositions(ctx, tx, window, positions, rowID); err != nil {
		return 0, err
	}
	return positions[at], nil
}

// placeAmongAll is placeRow over every row of the space, for rows that share a position (older data): it gives
// them positions of their own on the way.
func placeAmongAll(ctx context.Context, tx *sql.Tx, workspaceID id.ID, space pageSpace, databaseID, rowID id.ID,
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
