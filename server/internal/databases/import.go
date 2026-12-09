package databases

// CSV import (spec P2 9.3). The client parses the file and maps its columns; the server converts each
// cell with the type-change rules of P1 4.2 and writes every row in one transaction. Conversion runs before the
// write transaction and is checked again inside it.

import (
	"context"
	"fmt"
	"slices"
	"strings"
	"sync"
	"unicode/utf8"

	"github.com/coollabsio/orbit/server/internal/access"
	"github.com/coollabsio/orbit/server/internal/hooks"
	"github.com/coollabsio/orbit/server/internal/platform/db"
	"github.com/coollabsio/orbit/server/internal/platform/id"
	"github.com/coollabsio/orbit/server/internal/platform/timestamp"
)

const (
	// MaxTitleChars: characters of a row title (the page title limit).
	MaxTitleChars = 500
	// MaxImportColumns: CSV columns per import.
	MaxImportColumns = 100
	// importRowBatch: rows per insert statement (14 bound values each).
	importRowBatch = 200
)

// ImportTarget is where a CSV column goes: an existing property (Property), a new property of NewType named after
// the column (TypeTitle names the title column of a new database), or nowhere (Skip).
type ImportTarget struct {
	Property *id.ID
	NewType  PropertyType
	Skip     bool
}

type ImportColumn struct {
	Name   string
	Target ImportTarget
}

// CsvImport is parsed CSV rows and their column mapping. A row may be shorter than Columns (missing cells are
// empty), never longer.
type CsvImport struct {
	Columns []ImportColumn
	Rows    [][]string
}

// ImportResult is what an import did (or, as a dry run, would do).
type ImportResult struct {
	CreatedRows uint64 `json:"created_rows"`
	// Non-empty cells that became a value.
	Converted uint64 `json:"converted"`
	// Non-empty cells that do not fit their property and stay empty.
	Cleared uint64 `json:"cleared"`
	// Options added to select, multi-select and status properties.
	CreatedOptions uint64 `json:"created_options"`
	// Titles over 500 and texts over 10,000 characters that were cut.
	ValuesTruncated uint64 `json:"values_truncated"`
	// The same counts per CSV column, in column order (zero for skipped columns).
	Columns []ImportColumnResult `json:"columns"`
}

type ImportColumnResult struct {
	Converted       uint64 `json:"converted"`
	Cleared         uint64 `json:"cleared"`
	CreatedOptions  uint64 `json:"created_options"`
	ValuesTruncated uint64 `json:"values_truncated"`
}

// importMember is a workspace member a person cell can name.
type importMember struct {
	id          id.ID
	name, email string
}

// ImportRows are the rows to insert, converted.
type ImportRows struct{ rows []plannedRow }

func (r *ImportRows) Len() int { return len(r.rows) }

type plannedRow struct {
	title      string
	values     []PropertyValue
	searchText string
}

// importPlan is an import converted against one state of the database's properties.
type importPlan struct {
	// The properties after the import, in order.
	properties []Property
	// Properties the import adds.
	added []id.ID
	// Existing properties that gain options.
	grown  []id.ID
	rows   ImportRows
	result ImportResult
}

func (p *importPlan) changesSchema() bool { return len(p.added) > 0 || len(p.grown) > 0 }

// textFills is whether CSV text can fill a property of this type: files are uploads and unique IDs are numbered
// by the server.
func textFills(t PropertyType) bool { return t != TypeFiles && t != TypeUniqueID }

// unticked: "false", "no", "0" and friends are an unticked box, not a value that failed to convert.
func unticked(text string) bool {
	for _, word := range []string{"false", "no", "0", "-"} {
		if strings.EqualFold(text, word) && isASCII(text) {
			return true
		}
	}
	return false
}

// planImport converts input for a database with existing properties (none for a new database).
func planImport(existing []Property, members []importMember, input *CsvImport) (*importPlan, error) {
	columns := input.Columns
	if len(columns) == 0 || len(columns) > MaxImportColumns {
		return nil, fieldError("columns")
	}
	if len(input.Rows) > MaxRows {
		return nil, fieldError("rows")
	}
	for index, row := range input.Rows {
		if len(row) > len(columns) {
			return nil, fieldError(fmt.Sprintf("rows[%d]", index))
		}
	}
	newDatabase := len(existing) == 0
	properties := slices.Clone(existing)
	var added []id.ID
	// Column index → index in properties (-1: skipped).
	targets := make([]int, 0, len(columns))
	titleColumn := -1
	for index, column := range columns {
		targetError := fieldError(fmt.Sprintf("columns[%d].target", index))
		at := -1
		switch {
		case column.Target.Skip:
		case column.Target.Property != nil:
			if newDatabase {
				return nil, targetError
			}
			for i := range properties {
				if properties[i].ID == *column.Target.Property {
					at = i
					break
				}
			}
			if at < 0 || slices.Contains(targets, at) {
				return nil, targetError
			}
			kind := properties[at].Kind
			if (kind.Type.Computed() && kind.Type != TypeTitle) || !textFills(kind.Type) {
				return nil, targetError
			}
		default:
			t := column.Target.NewType
			title := t == TypeTitle
			if (title && !newDatabase) || (t.Computed() && !title) || !textFills(t) {
				return nil, targetError
			}
			name := strings.TrimFunc(column.Name, isRustWhitespace)
			if name == "" || utf8.RuneCountInString(name) > MaxNameChars {
				return nil, fieldError(fmt.Sprintf("columns[%d].name", index))
			}
			property := Property{ID: id.New(), Name: name, Kind: DefaultKind(t)}
			added = append(added, property.ID)
			// A new database lists its title first.
			if title {
				properties = append([]Property{property}, properties...)
				for i := range targets {
					if targets[i] >= 0 {
						targets[i]++
					}
				}
				at = 0
			} else {
				properties = append(properties, property)
				at = len(properties) - 1
			}
		}
		if at >= 0 && properties[at].Kind.Type == TypeTitle {
			if titleColumn >= 0 {
				return nil, fieldError("columns")
			}
			titleColumn = index
		}
		targets = append(targets, at)
	}
	if titleColumn < 0 {
		return nil, fieldError("columns")
	}
	if len(properties) > MaxProperties {
		return nil, ErrPropertyLimit
	}
	for position := range properties {
		properties[position].Position = int64(position)
	}

	people := newImportPeople(members)
	rowCount := len(input.Rows)
	titles := make([]string, rowCount)
	values := make([][]PropertyValue, rowCount)
	result := ImportResult{CreatedRows: uint64(rowCount), Columns: make([]ImportColumnResult, len(columns))}
	var grown []id.ID
	for index, at := range targets {
		if at < 0 {
			continue
		}
		cell := func(row []string) string {
			if index < len(row) {
				return row[index]
			}
			return ""
		}
		counts := &result.Columns[index]
		property := &properties[at]
		if property.Kind.Type == TypeTitle {
			for row, cells := range input.Rows {
				text := strings.TrimFunc(cell(cells), isRustWhitespace)
				cut := takeChars(text, MaxTitleChars)
				if len(cut) < len(text) {
					counts.ValuesTruncated++
				}
				if cut != "" {
					counts.Converted++
				}
				titles[row] = cut
			}
			continue
		}
		optionsBefore := len(property.Kind.Options)
		for row, cells := range input.Rows {
			text := strings.TrimFunc(cell(cells), isRustWhitespace)
			if text == "" {
				continue
			}
			value := convertCell(&property.Kind, text, people, counts)
			switch {
			case value != nil:
				counts.Converted++
				values[row] = append(values[row], PropertyValue{PropertyID: property.ID, Value: value})
			case property.Kind.Type == TypeCheckbox && unticked(text):
			default:
				counts.Cleared++
			}
		}
		created := len(property.Kind.Options) - optionsBefore
		counts.CreatedOptions = uint64(created)
		if created > 0 && !slices.Contains(added, property.ID) {
			grown = append(grown, property.ID)
		}
	}
	for _, counts := range result.Columns {
		result.Converted += counts.Converted
		result.Cleared += counts.Cleared
		result.CreatedOptions += counts.CreatedOptions
		result.ValuesTruncated += counts.ValuesTruncated
	}
	rows := make([]plannedRow, rowCount)
	for i := range rows {
		byID := make(map[id.ID]CellValue, len(values[i]))
		for _, value := range values[i] {
			byID[value.PropertyID] = *value.Value
		}
		rows[i] = plannedRow{title: titles[i], values: values[i], searchText: searchText(properties, byID)}
	}
	return &importPlan{properties: properties, added: added, grown: grown, rows: ImportRows{rows: rows},
		result: result}, nil
}

// convertCell is one non-empty, trimmed cell under kind. Selects match option names (case ignored) and add the
// missing ones up to MaxOptions; multi-selects and people split on ",".
func convertCell(kind *PropertyKind, text string, people importPeople, counts *ImportColumnResult) *CellValue {
	switch kind.Type {
	case TypeText:
		if utf8.RuneCountInString(text) > MaxTextChars {
			counts.ValuesTruncated++
		}
		return scalarFromText(TypeText, text)
	case TypeNumber, TypeURL, TypeEmail, TypePhone, TypeCheckbox, TypeDate:
		return scalarFromText(kind.Type, text)
	case TypeSelect, TypeStatus:
		if optionID, ok := chooseOption(kind, text); ok {
			return &CellValue{Kind: CellChoice, Text: optionID}
		}
		return nil
	case TypeMultiSelect:
		var ids []string
		for _, name := range strings.Split(text, ",") {
			if optionID, ok := chooseOption(kind, name); ok && !slices.Contains(ids, optionID) &&
				len(ids) < MaxCellItems {
				ids = append(ids, optionID)
			}
		}
		if len(ids) == 0 {
			return nil
		}
		return &CellValue{Kind: CellChoices, Choices: ids}
	case TypePerson:
		var ids []id.ID
		for _, name := range strings.Split(text, ",") {
			if userID, ok := people.find(name); ok && !slices.Contains(ids, userID) && len(ids) < MaxCellItems {
				ids = append(ids, userID)
			}
		}
		if len(ids) == 0 {
			return nil
		}
		return &CellValue{Kind: CellPeople, People: ids}
	}
	// A CSV cell holds titles, not page ids: relations import from Notion only.
	return nil
}

// chooseOption is the id of the option named name (case ignored), added when missing and there is room.
func chooseOption(kind *PropertyKind, name string) (string, bool) {
	name = takeChars(strings.TrimFunc(name, isRustWhitespace), MaxNameChars)
	if name == "" {
		return "", false
	}
	lower := rustLower(name)
	for _, option := range kind.Options {
		if rustLower(option.Name) == lower {
			return option.ID, true
		}
	}
	if len(kind.Options) >= MaxOptions || !kind.HasOptions() {
		return "", false
	}
	optionID := id.New().String()
	kind.Options = append(slices.Clone(kind.Options), StatusOption{ID: optionID, Name: name, Color: ColorDefault,
		Group: GroupTodo})
	return optionID, true
}

// importPeople are the members by lowercased display name and email.
type importPeople map[string]id.ID

func newImportPeople(members []importMember) importPeople {
	byKey := importPeople{}
	for _, member := range members {
		if _, ok := byKey[rustLower(member.email)]; !ok {
			byKey[rustLower(member.email)] = member.id
		}
	}
	for _, member := range members {
		if _, ok := byKey[rustLower(member.name)]; !ok {
			byKey[rustLower(member.name)] = member.id
		}
	}
	return byKey
}

func (p importPeople) find(text string) (id.ID, bool) {
	key := rustLower(strings.TrimFunc(text, isRustWhitespace))
	if key == "" {
		return id.ID{}, false
	}
	userID, ok := p[key]
	return userID, ok
}

func importMembers(ctx context.Context, q db.Querier, workspaceID id.ID) ([]importMember, error) {
	rows, err := q.QueryContext(ctx, "SELECT users.id AS id, users.display_name AS display_name, users.email AS email "+
		"FROM memberships JOIN users ON users.id = memberships.user_id "+
		"WHERE memberships.workspace_id = $1 AND memberships.role <> 'guest' ORDER BY users.id", workspaceID.String())
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	var out []importMember
	for rows.Next() {
		var userID, name, email string
		if err := rows.Scan(&userID, &name, &email); err != nil {
			return nil, err
		}
		parsed, err := parseID(userID)
		if err != nil {
			return nil, err
		}
		out = append(out, importMember{id: parsed, name: name, email: email})
	}
	return out, rows.Err()
}

// sameSchema is whether two property lists have the same ids, kinds and order (a plan made for one fits the
// other).
func sameSchema(left, right []Property) bool {
	if len(left) != len(right) {
		return false
	}
	for i := range left {
		if left[i].ID != right[i].ID || left[i].Kind.Type != right[i].Kind.Type ||
			left[i].Kind.ConfigText() != right[i].Kind.ConfigText() {
			return false
		}
	}
	return true
}

// afterImportBatches is a test hook: databaseID → a func that runs after each committed batch of an import into it.
var afterImportBatches sync.Map

// insertImportRows inserts converted rows at the end of databaseID, importRowBatch rows per write transaction of
// batches. Person values keep only current members. When capped, each transaction checks the row cap and the
// trial for its rows, so writes that landed between batches count. unique, when the database has one, numbers the
// rows of each transaction in their order, from its next number then.
func insertImportRows(ctx context.Context, batches *WriteBatches, workspaceID, databaseID id.ID, space pageSpace,
	actorID id.ID, rows *ImportRows, unique *Property, capped bool, now timestamp.Millis) error {
	if rows == nil || len(rows.rows) == 0 {
		return nil
	}
	if hook, ok := afterImportBatches.Load(databaseID); ok {
		batches.afterCommit = hook.(func())
	}
	tx, err := batches.Next(ctx, 0)
	if err != nil {
		return err
	}
	list, err := strings1(ctx, tx, "SELECT user_id FROM memberships WHERE workspace_id = $1 AND role <> 'guest'",
		workspaceID.String())
	if err != nil {
		return err
	}
	members := make(map[string]bool, len(list))
	for _, member := range list {
		members[member] = true
	}
	var start int64
	if err := tx.QueryRowContext(ctx, "SELECT CAST(COALESCE(MAX(position) + $2, 0) AS BIGINT) FROM pages "+
		"WHERE parent_id = $1", databaseID.String(), int64(rowGap)).Scan(&start); err != nil {
		return err
	}
	workspace, database, actor := workspaceID.String(), databaseID.String(), actorID.String()
	var teamspace, owner any
	if space.teamspace != nil {
		teamspace = space.teamspace.String()
	}
	if space.owner != nil {
		owner = space.owner.String()
	}
	for chunk := 0; chunk < len(rows.rows); chunk += importRowBatch {
		end := min(chunk+importRowBatch, len(rows.rows))
		ids := make([]string, end-chunk)
		query := db.NewSqlBuilder("INSERT INTO pages (id, workspace_id, parent_id, teamspace_id, owner_id, title, " +
			"position, creator_id, updated_by, version, created_at, updated_at, content_json, content_text, " +
			"property_text, title_key) VALUES ")
		var cells []newCell
		for index := chunk; index < end; index++ {
			row := rows.rows[index]
			rowID := id.New().String()
			ids[index-chunk] = rowID
			if index > chunk {
				query.Push(", ")
			}
			query.Push("(").PushBind(rowID)
			query.Push(", ").PushBind(workspace)
			query.Push(", ").PushBind(database)
			query.Push(", ").PushBind(teamspace)
			query.Push(", ").PushBind(owner)
			query.Push(", ").PushBind(row.title)
			query.Push(", ").PushBind(start + int64(index)*rowGap)
			query.Push(", ").PushBind(actor)
			query.Push(", ").PushBind(actor)
			query.Push(", 0, ").PushBind(int64(now))
			query.Push(", ").PushBind(int64(now))
			query.Push(", '[]', '', ").PushBind(row.searchText)
			query.Push(", ").PushBind(TextKey(row.title))
			query.Push(")")
			for _, value := range row.values {
				cell := *value.Value
				if cell.Kind == CellPeople {
					var kept []id.ID
					for _, person := range cell.People {
						if members[person.String()] {
							kept = append(kept, person)
						}
					}
					if len(kept) == 0 {
						continue
					}
					cell.People = kept
				}
				cells = append(cells, newCellOf(rowID, value.PropertyID, cell))
			}
		}
		tx, err := batches.Next(ctx, end-chunk)
		if err != nil {
			return err
		}
		if capped {
			if err := ensureRowCapacity(ctx, tx, databaseID, int64(len(ids))); err != nil {
				return err
			}
			if err := ensureTrialCapacity(ctx, tx, workspaceID, int64(len(ids))); err != nil {
				return err
			}
		}
		if unique != nil {
			next, err := nextUniqueNumber(ctx, tx, unique)
			if err != nil {
				return err
			}
			for at, rowID := range ids {
				cells = append(cells, newCellOf(rowID, unique.ID,
					CellValue{Kind: CellUniqueID, UniqueID: next + int64(at)}))
			}
			if err := setNextUniqueNumber(ctx, tx, unique, next+int64(len(ids))); err != nil {
				return err
			}
		}
		if _, err := tx.ExecContext(ctx, query.SQL(), query.Args()...); err != nil {
			return err
		}
		if err := insertCells(ctx, tx, workspaceID, actorID, now, cells); err != nil {
			return err
		}
	}
	return nil
}

// ImportCSV adds the CSV rows to the database (a merge adds rows, it never changes existing ones), with the new
// properties and options the mapping asks for. The schema change and the first 200 rows commit together, then each
// next 200 rows: a failure part way keeps the rows written so far. dryRun converts and counts without writing.
func (s *Store) ImportCSV(ctx context.Context, workspaceID, databaseID, actorID id.ID, input CsvImport, dryRun bool,
	requestID string, now timestamp.Millis) (ImportResult, error) {
	adding := int64(len(input.Rows))
	read, err := s.db.Transaction(ctx)
	if err != nil {
		return ImportResult{}, err
	}
	snapshot, members, err := func() ([]Property, []importMember, error) {
		defer read.Rollback()
		if _, err := open(ctx, read, workspaceID, databaseID, actorID); err != nil {
			return nil, nil, err
		}
		snapshot, err := propertiesInTx(ctx, read, databaseID)
		if err != nil {
			return nil, nil, err
		}
		members, err := importMembers(ctx, read, workspaceID)
		if err != nil {
			return nil, nil, err
		}
		if dryRun {
			if err := ensureRowCapacity(ctx, read, databaseID, adding); err != nil {
				return nil, nil, err
			}
		}
		return snapshot, members, nil
	}()
	if err != nil {
		return ImportResult{}, err
	}
	planned, err := planImport(snapshot, members, &input)
	if err != nil {
		return ImportResult{}, err
	}
	if dryRun {
		return planned.result, nil
	}

	tx, err := s.db.ImmediateTransaction(ctx)
	if err != nil {
		return ImportResult{}, err
	}
	defer tx.Rollback()
	page, err := open(ctx, tx, workspaceID, databaseID, actorID)
	if err != nil {
		return ImportResult{}, err
	}
	current, err := propertiesInTx(ctx, tx, databaseID)
	if err != nil {
		return ImportResult{}, err
	}
	// The schema changed since the snapshot: convert again against the current one.
	plan := planned
	if !sameSchema(snapshot, current) {
		if plan, err = planImport(current, members, &input); err != nil {
			return ImportResult{}, err
		}
	}
	if plan.changesSchema() {
		if err := unlocked(page); err != nil {
			return ImportResult{}, err
		}
	}
	if err := ensureRowCapacity(ctx, tx, databaseID, adding); err != nil {
		return ImportResult{}, err
	}
	if err := hooks.EnsureTrialCapacity(ctx, tx, workspaceID, hooks.TrialLimitPages, adding); err != nil {
		return ImportResult{}, err
	}
	for _, property := range plan.properties {
		switch {
		case slices.Contains(plan.added, property.ID):
			if err := insertProperty(ctx, tx, workspaceID, databaseID, property, now); err != nil {
				return ImportResult{}, err
			}
		case slices.Contains(plan.grown, property.ID):
			if _, err := tx.ExecContext(ctx, "UPDATE database_properties SET config_json = $1, updated_at = $2 "+
				"WHERE id = $3", property.Kind.ConfigText(), int64(now), property.ID.String()); err != nil {
				return ImportResult{}, err
			}
		}
	}
	if len(plan.added) > 0 {
		if err := renumberRows(ctx, tx, "database_properties", propertiesIDs(plan.properties)); err != nil {
			return ImportResult{}, err
		}
		views, err := rawViews(ctx, tx, databaseID, allViews)
		if err != nil {
			return ImportResult{}, err
		}
		for _, view := range views {
			for _, property := range plan.properties {
				if slices.Contains(plan.added, property.ID) {
					view.Config.Columns = append(view.Config.Columns, property.column())
				}
			}
			if err := writeViewConfig(ctx, tx, view.ID, view.Config, now); err != nil {
				return ImportResult{}, err
			}
		}
	}
	var unique *Property
	if at := slices.IndexFunc(plan.properties, func(property Property) bool {
		return property.Kind.Type == TypeUniqueID
	}); at >= 0 {
		unique = &plan.properties[at]
	}
	batches := NewWriteBatches(s.db, workspaceID, tx)
	defer batches.Rollback()
	if err := insertImportRows(ctx, batches, workspaceID, databaseID, page.space(actorID), actorID, &plan.rows,
		unique, true, now); err != nil {
		return ImportResult{}, err
	}
	if tx, err = batches.Finish(ctx); err != nil {
		return ImportResult{}, err
	}
	// A new status property shows its default option on the rows that were already there, and the search text of
	// numbered rows lacks their number: the job writes it, a batch per transaction.
	if plan.changesSchema() || unique != nil && len(plan.rows.rows) > 0 {
		if err := refreshSearchTextLater(ctx, tx, workspaceID, databaseID, now); err != nil {
			return ImportResult{}, err
		}
	}
	added := make([]string, len(plan.added))
	for i, propertyID := range plan.added {
		added[i] = propertyID.String()
	}
	if err := recordWith(ctx, tx, workspaceID, actorID, "database.rows_imported", databaseID, map[string]any{
		"rows": plan.result.CreatedRows, "property_ids": added}, requestID, now); err != nil {
		return ImportResult{}, err
	}
	if err := queueComputedIn(ctx, tx, computedPayload{DatabaseID: &databaseID}, now); err != nil {
		return ImportResult{}, err
	}
	if err := tx.Commit(); err != nil {
		return ImportResult{}, err
	}
	return plan.result, nil
}

// CSVSchema is a new database's schema from a CSV, for the page store's database creation: the mapped columns as
// properties (the title first) and one table view showing them, with the converted rows. One column must target
// a new title, the others new properties or Skip.
func (s *Store) CSVSchema(ctx context.Context, workspaceID, actorID id.ID, input CsvImport) (*DatabaseSchema,
	ImportResult, error) {
	tx, err := s.db.Transaction(ctx)
	if err != nil {
		return nil, ImportResult{}, err
	}
	members, err := func() ([]importMember, error) {
		defer tx.Rollback()
		if _, err := access.Require(ctx, tx, workspaceID, actorID); err != nil {
			return nil, accessError(err)
		}
		return importMembers(ctx, tx, workspaceID)
	}()
	if err != nil {
		return nil, ImportResult{}, err
	}
	plan, err := planImport(nil, members, &input)
	if err != nil {
		return nil, ImportResult{}, err
	}
	views := []DatabaseView{{ID: id.New(), Name: "Table", Type: ViewTable, Config: configForProperties(plan.properties)}}
	rows := plan.rows
	return &DatabaseSchema{properties: plan.properties, views: views, rows: &rows}, plan.result, nil
}
