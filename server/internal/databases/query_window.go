package databases

// The window of a calendar or a timeline query (spec 2026-11-24 "database rows at scale", 4.4): the local days a
// row covers, as rowSpan of calendar.ts and barOf of timeline.ts.

import (
	"time"

	"github.com/coollabsio/orbit/server/internal/platform/id"
)

// daySpan is local days (civil dates at UTC midnight), both included.
type daySpan struct {
	start, end time.Time
}

func (s daySpan) overlaps(other daySpan) bool {
	return !s.start.After(other.end) && !s.end.Before(other.start)
}

// placement is the properties that place the rows of a calendar or a timeline: a row runs from the start
// property's start to the end property's date, or to the start property's own end when there is no end property
// (always on a calendar).
type placement struct {
	start *Property
	end   *Property
	// timeline: the view is a timeline (it has bounds).
	timeline bool
}

// placementOf is the placement of a repaired config; nil for another view type, or a calendar or a timeline
// without a date property.
func placementOf(viewType ViewType, config ViewConfig, properties []Property) *placement {
	property := func(propertyID *id.ID) *Property {
		if propertyID == nil {
			return nil
		}
		return findProperty(properties, *propertyID)
	}
	switch viewType {
	case ViewCalendar:
		if start := property(config.DatePropertyID); start != nil {
			return &placement{start: start}
		}
	case ViewTimeline:
		if start := property(config.StartPropertyID); start != nil {
			return &placement{start: start, end: property(config.EndPropertyID), timeline: true}
		}
	}
	return nil
}

// key is the property ids, for a cursor's hash.
func (p *placement) key() any {
	var end any
	if p.end != nil {
		end = p.end.ID.String()
	}
	return []any{p.start.ID.String(), end}
}

// span is the local days row covers in location; an end before the start is the start. false: the row has no
// date (a timeline: no start).
func (p *placement) span(row *DatabaseRow, location *time.Location) (daySpan, bool) {
	c := cellOf(row, p.start)
	if c == nil || c.kind != cellDate {
		return daySpan{}, false
	}
	end := c.start
	switch {
	case p.end != nil:
		if e := cellOf(row, p.end); e != nil && e.kind == cellDate {
			end = e.start
		}
	case c.end != nil:
		end = *c.end
	}
	start := c.start.day(location)
	last := end.day(location)
	if last.Before(start) {
		last = start
	}
	return daySpan{start: start, end: last}, true
}

// window is what a request keeps of a calendar or a timeline: the rows that cover a day of days, or (days nil)
// the rows the view cannot place.
type window struct {
	days *daySpan
}

// windowRows is the rows that w asks for.
func windowRows(rows []DatabaseRow, p *placement, w window, location *time.Location) []DatabaseRow {
	kept := rows[:0:0]
	for i := range rows {
		span, ok := p.span(&rows[i], location)
		if w.days != nil && ok && span.overlaps(*w.days) || w.days == nil && !ok {
			kept = append(kept, rows[i])
		}
	}
	return kept
}

// bounds is the first start day and the last end day of the rows that have a span: what timelineRange of
// timeline.ts reads of its bars.
func bounds(rows []DatabaseRow, p *placement, location *time.Location) (daySpan, bool) {
	var out daySpan
	found := false
	for i := range rows {
		span, ok := p.span(&rows[i], location)
		if !ok {
			continue
		}
		if !found {
			out, found = span, true
			continue
		}
		if span.start.Before(out.start) {
			out.start = span.start
		}
		if span.end.After(out.end) {
			out.end = span.end
		}
	}
	return out, found
}
