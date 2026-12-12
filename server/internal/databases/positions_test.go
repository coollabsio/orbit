package databases

import (
	"math/rand/v2"
	"slices"
	"testing"

	"github.com/coollabsio/orbit/server/internal/platform/id"
)

// memorySide is a rowSide over rows held in memory (nearest first), counting the rows it hands out.
func memorySide(rows []slot, read *int) *rowSide {
	return &rowSide{more: func(from *slot, limit int) ([]slot, error) {
		start := 0
		if from != nil {
			start = slices.IndexFunc(rows, func(s slot) bool { return s.id == from.id }) + 1
		}
		out := rows[start:min(start+limit, len(rows))]
		*read += len(out)
		return out, nil
	}}
}

// A placement that reads only the rows around its place gives every row the position that sparsePositions gives
// it over the whole list, and reads a few rows while the gap has room.
func TestPlaceBetweenGivesThePositionsOfTheWholeList(t *testing.T) {
	random := rand.New(rand.NewPCG(7, 9))
	for round := range 3000 {
		n := random.IntN(300)
		list := make([]slot, n)
		position := int64(random.IntN(5)) * -rowGap
		for i := range list {
			list[i] = slot{id: id.New(), position: position, placed: true}
			switch round % 3 {
			case 0: // Numbered without gaps, as older code did.
				position++
			case 1: // Crowded.
				position += 1 + int64(random.IntN(3000))
			default:
				position += 1 + int64(random.IntN(2*rowGap))
			}
		}
		at := random.IntN(n + 1)
		newRow := slot{id: id.New()}
		var read int
		before := slices.Clone(list[:at])
		slices.Reverse(before)
		window, positions, index, ok, err := placeBetween(memorySide(before, &read), memorySide(list[at:], &read),
			newRow)
		if err != nil || !ok {
			t.Fatalf("round %d: ok %v, %v", round, ok, err)
		}
		whole := slices.Insert(slices.Clone(list), at, newRow)
		want := sparsePositions(whole)
		got := make([]int64, len(whole))
		for i, s := range whole {
			got[i] = s.position
		}
		for i, s := range window {
			got[slices.IndexFunc(whole, func(w slot) bool { return w.id == s.id })] = positions[i]
		}
		if !slices.Equal(got, want) {
			t.Fatalf("round %d (n %d, at %d): positions %v, want %v", round, n, at, got, want)
		}
		if window[index].id != newRow.id {
			t.Fatalf("round %d: the new row is not at %d", round, index)
		}
		if want[at] != positions[index] {
			t.Fatalf("round %d: new row at %d, want %d", round, positions[index], want[at])
		}
		if round%3 == 2 && read > 4 {
			t.Fatalf("round %d: read %d rows around a gap with room", round, read)
		}
	}
}

func TestPlaceBetweenRefusesRowsThatSharePosition(t *testing.T) {
	list := []slot{{id: id.New(), position: 0, placed: true}, {id: id.New(), position: 5, placed: true},
		{id: id.New(), position: 5, placed: true}, {id: id.New(), position: 9, placed: true}}
	var read int
	before := []slot{list[1], list[0]}
	if _, _, _, ok, err := placeBetween(memorySide(before, &read), memorySide(list[2:], &read),
		slot{id: id.New()}); ok || err != nil {
		t.Fatalf("ok %v (%v), want the whole list", ok, err)
	}
}
