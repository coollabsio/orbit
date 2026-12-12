package databases

// Board columns and lanes of a query (groupRows and laneRows of board.ts): which group each row is in, and the
// groups in board order.

import (
	"slices"

	"github.com/coollabsio/orbit/server/internal/platform/id"
)

// boardGroup is one board column or lane: a group of the property, and the indexes of its rows in the rows it was
// made from.
type boardGroup struct {
	key    *string
	rows   []int
	hidden bool
}

// boardLane is a lane: its group, and the board's columns with only the lane's rows.
type boardLane struct {
	group   boardGroup
	columns []boardGroup
}

// groupIDs is the groups a row is in (groupIdsOf of board.ts). A select or status has one (a row with no status
// sits in its first todo option); a multi-select or person has one per value. A value naming a deleted option
// counts as no value. A checkbox is "true" or "false".
func groupIDs(row *DatabaseRow, property *Property) []*string {
	c := cellOf(row, property)
	if property.Kind.Type == TypeCheckbox {
		value := "false"
		if c != nil {
			value = "true"
		}
		return []*string{&value}
	}
	var ids []*string
	switch {
	case c == nil:
	case property.Kind.Type == TypePerson && c.kind == cellPeople:
		for _, person := range c.people {
			text := person.String()
			ids = append(ids, &text)
		}
	case c.kind == cellChoice:
		if property.Kind.HasOption(c.text) {
			ids = append(ids, &c.text)
		}
	case c.kind == cellChoices:
		for i := range c.ids {
			if property.Kind.HasOption(c.ids[i]) {
				ids = append(ids, &c.ids[i])
			}
		}
	}
	if len(ids) == 0 {
		return []*string{nil}
	}
	return ids
}

// boardFits is whether key names a column or lane the board can list: a group of the property, and not
// "No <property>" for a status (a status has no such group).
func boardFits(property *Property, key *string) bool {
	return groupFits(property.Kind, key) && !(key == nil && property.Kind.Type == TypeStatus)
}

// groupsOf is the groups of property in order (groupsOf of board.ts), each with the indexes of its rows in rows.
// hideEmpty leaves out the groups with no rows.
func groupsOf(rows []DatabaseRow, property *Property, order, hidden []*string, hideEmpty bool,
	members map[id.ID]string) []boardGroup {
	var named []string
	seen := map[string]bool{}
	for i := range rows {
		for _, group := range groupIDs(&rows[i], property) {
			if group != nil && !seen[*group] {
				seen[*group] = true
				named = append(named, *group)
			}
		}
	}
	groups := boardOrder(property, named, order, hidden, members)
	at := map[string]int{}
	for i, group := range groups {
		at[groupKey(group.key)] = i
	}
	for index := range rows {
		for _, group := range groupIDs(&rows[index], property) {
			if at, ok := at[groupKey(group)]; ok {
				groups[at].rows = append(groups[at].rows, index)
			}
		}
	}
	if hideEmpty {
		groups = slices.DeleteFunc(groups, func(group boardGroup) bool { return len(group.rows) == 0 })
	}
	return groups
}

// boardOrder is the groups of property in board order, without rows: order first, then the rest. A select or
// multi-select follows its option order, with "No <property>" first; a status has no such group. A person lists
// the people that named holds (the people the rows name) by name (members; unknown users last), then
// "No <property>". A checkbox is unchecked, then checked.
func boardOrder(property *Property, named []string, order, hidden []*string,
	members map[id.ID]string) []boardGroup {
	var rest []*string
	switch property.Kind.Type {
	case TypeCheckbox:
		unchecked, checked := "false", "true"
		rest = []*string{&unchecked, &checked}
	case TypePerson:
		people := slices.Clone(named)
		name := func(text string) (string, bool) {
			parsed, err := id.Parse(text)
			if err != nil {
				return "", false
			}
			name, ok := members[parsed]
			return name, ok
		}
		slices.SortFunc(people, func(a, b string) int {
			nameA, knownA := name(a)
			nameB, knownB := name(b)
			if knownA != knownB {
				if knownA {
					return -1
				}
				return 1
			}
			if knownA {
				if order := compareText(nameA, nameB); order != 0 {
					return order
				}
			}
			return compareStrings(a, b)
		})
		for i := range people {
			rest = append(rest, &people[i])
		}
		rest = append(rest, nil)
	default:
		if property.Kind.Type != TypeStatus {
			rest = append(rest, nil)
		}
		for i := range property.Kind.Options {
			rest = append(rest, &property.Kind.Options[i].ID)
		}
	}
	inRest := map[string]bool{}
	for _, group := range rest {
		inRest[groupKey(group)] = true
	}
	isHidden := map[string]bool{}
	for _, group := range hidden {
		isHidden[groupKey(group)] = true
	}
	seen := map[string]bool{}
	var groups []boardGroup
	add := func(group *string) {
		key := groupKey(group)
		if seen[key] {
			return
		}
		seen[key] = true
		groups = append(groups, boardGroup{key: group, hidden: isHidden[key]})
	}
	for _, group := range order {
		if inRest[groupKey(group)] || (property.Kind.Type == TypePerson && group != nil) {
			add(group)
		}
	}
	for _, group := range rest {
		add(group)
	}
	return groups
}

// groupRows is the board columns of rows (groupRows of board.ts), grouped by property in group_order, then the
// property's other groups. A row with several values is in each of their columns. Hidden columns stay with
// hidden; hide_empty_groups leaves out the columns with no rows.
func groupRows(rows []DatabaseRow, property *Property, config ViewConfig, members map[id.ID]string) []boardGroup {
	return groupsOf(rows, property, config.GroupOrder, config.HiddenGroups, config.HideEmptyGroups, members)
}

// laneRows is the lanes of a board with sub-groups (laneRows of board.ts): the groups of laneProperty in
// sub_group_order, each with the board's columns (groupRows of all rows, so every lane has the same columns)
// holding only the lane's rows. hide_empty_groups leaves out the lanes with no rows.
func laneRows(rows []DatabaseRow, property, laneProperty *Property, config ViewConfig,
	members map[id.ID]string) []boardLane {
	columns := groupRows(rows, property, config, members)
	lanes := groupsOf(rows, laneProperty, config.SubGroupOrder, config.HiddenSubGroups, config.HideEmptyGroups,
		members)
	out := make([]boardLane, len(lanes))
	for i, lane := range lanes {
		inLane := map[int]bool{}
		for _, row := range lane.rows {
			inLane[row] = true
		}
		laneColumns := make([]boardGroup, len(columns))
		for j, column := range columns {
			kept := []int{}
			for _, row := range column.rows {
				if inLane[row] {
					kept = append(kept, row)
				}
			}
			laneColumns[j] = boardGroup{key: column.key, rows: kept, hidden: column.hidden}
		}
		out[i] = boardLane{group: lane, columns: laneColumns}
	}
	return out
}
