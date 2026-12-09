package databases

// The writer of stored formula and rollup values (spec 5.2, 9.19, 9.22): page_computed_values,
// page_computed_items, page_computed_properties and page_computed_sources, and the only code that clears marks of
// page_computed_dirty. The job writes them, and a write stores its own row's values (storeRowValues).
// The triggers of migration 20261209081759_computed_values mark a row in the transaction of every write that can
// change one of its stored values; storageOf decides what is stored.
//
//   - Current: a read uses a stored value only when its property's fingerprint is the one the current config
//     gives, the property is ready (every live row has a value of its epoch), the value has that epoch and its row
//     has no mark. One statement checks all of it (readStored).
//   - Job docs.computed_values: syncs each property's fingerprint (a change bumps its epoch and clears ready),
//     stores every row of a property that is not ready, then recomputes the marked rows. Each round computes in a
//     read, then writes in one workspace transaction of at most computedBatch rows, keeping a value only when its
//     epoch and mark did not change meanwhile.

import (
	"context"
	"database/sql"
	"encoding/json"
	"log/slog"
	"maps"
	"slices"
	"time"

	"github.com/coollabsio/orbit/server/internal/platform/db"
	"github.com/coollabsio/orbit/server/internal/platform/id"
	"github.com/coollabsio/orbit/server/internal/platform/jobs"
	"github.com/coollabsio/orbit/server/internal/platform/jsonx"
	"github.com/coollabsio/orbit/server/internal/platform/timestamp"
)

// ComputedValuesJob stores the values of formulas and rollups (spec 9.19). A schedule runs it at startup, then
// hourly; writes and reads that leave stale values queue it.
const ComputedValuesJob = "docs.computed_values"

// ComputedValuesKind runs one job at a time on the cluster, so the job is the only writer of stored values.
func ComputedValuesKind() jobs.JobKind {
	return jobs.NewJobKind(ComputedValuesJob).WithConcurrencyLimit(1)
}

// computedBatch: rows per round of the job (one write transaction).
const computedBatch = 200

// computedPayload is what one run syncs before it stores values: every database (empty payload), one database,
// or none (Drain).
type computedPayload struct {
	DatabaseID *id.ID `json:"database_id,omitempty"`
	Drain      bool   `json:"drain,omitempty"`
}

// storedValue is a computed value as the SQL engine reads it: the keys come from the memory engine's cell of the
// value, so the two engines read the same thing.
type storedValue struct {
	valueJSON *string
	// The JSON string of the display text (searchCellText): what text rules and searches read.
	textJSON *string
	keys     cellKeys
}

// storedValueOf is the stored form of a value of the formula or rollup property (present false: no value). The
// value goes through its JSON text, so the cell is the one a read of the stored value gets.
func storedValueOf(property Property, raw any, present bool) (storedValue, error) {
	if !present {
		return storedValue{}, nil
	}
	text, err := jsonx.Marshal(raw)
	if err != nil {
		return storedValue{}, err
	}
	valueJSON := string(text)
	decoded, err := decodeStored(valueJSON)
	if err != nil {
		return storedValue{}, err
	}
	out := storedValue{valueJSON: &valueJSON}
	row := DatabaseRow{Values: map[string]any{property.ID.String(): decoded}}
	c := cellOf(&row, &property)
	if c == nil {
		return out, nil
	}
	display, err := jsonx.Marshal(searchCellText(&row, &property, &QueryContext{}))
	if err != nil {
		return storedValue{}, err
	}
	displayJSON := string(display)
	out.textJSON = &displayJSON
	switch c.kind {
	case cellNumber:
		out.keys.num = &c.number
	case cellChecked:
		one := 1.0
		out.keys.num = &one
	case cellText:
		key := TextKey(c.text)
		out.keys.text = &key
	case cellList:
		key := TextKey(c.joined())
		out.keys.text, out.keys.items = &key, c.ids
	case cellDate:
		out.keys, _ = storedKeys(PropertyKind{Type: TypeDate, Date: defaultDateConfig()}, valueJSON)
	}
	return out, nil
}

// computedTargets is every database the relations of properties link to, with its properties and whether every
// reader can read its rows.
func computedTargets(ctx context.Context, q db.Querier, properties []Property) (map[id.ID]computedTarget, error) {
	targets := map[id.ID]computedTarget{}
	for _, property := range properties {
		if property.Kind.Type != TypeRelation {
			continue
		}
		databaseID := property.Kind.Relation.DatabaseID
		if _, ok := targets[databaseID]; ok {
			continue
		}
		var space sql.NullString
		err := q.QueryRowContext(ctx, "SELECT teamspace_id FROM pages WHERE id = $1 AND kind = 'database'",
			databaseID).Scan(&space)
		if err == sql.ErrNoRows {
			continue
		}
		if err != nil {
			return nil, err
		}
		targetProperties, err := propertiesInTx(ctx, q, databaseID)
		if err != nil {
			return nil, err
		}
		targets[databaseID] = computedTarget{properties: targetProperties, open: space.Valid}
	}
	return targets, nil
}

// storages is the storage of each stored formula and rollup of properties, and why each other one is not stored.
func storages(ctx context.Context, q db.Querier, properties []Property) (map[id.ID]storage, map[id.ID]string,
	error) {
	stored, unstored := map[id.ID]storage{}, map[id.ID]string{}
	if !slices.ContainsFunc(properties, func(p Property) bool {
		return p.Kind.Type == TypeFormula || p.Kind.Type == TypeRollup
	}) {
		return stored, unstored, nil
	}
	targets, err := computedTargets(ctx, q, properties)
	if err != nil {
		return nil, nil, err
	}
	for _, property := range properties {
		if property.Kind.Type != TypeFormula && property.Kind.Type != TypeRollup {
			continue
		}
		if s, reason := storageOf(property, properties, targets); reason == "" {
			stored[property.ID] = s
		} else {
			unstored[property.ID] = reason
		}
	}
	return stored, unstored, nil
}

// computedEntry is a row of page_computed_properties.
type computedEntry struct {
	fingerprint string
	epoch       int64
	ready       bool
	// A row of the property is marked.
	dirty bool
}

func computedEntries(ctx context.Context, q db.Querier, databaseID id.ID) (map[id.ID]computedEntry, error) {
	out := map[id.ID]computedEntry{}
	err := each(ctx, q, "SELECT p.property_id, p.fingerprint, p.epoch, p.ready, "+
		"EXISTS (SELECT 1 FROM page_computed_dirty d WHERE d.property_id = p.property_id) "+
		"FROM page_computed_properties p WHERE p.database_id = $1", []any{databaseID}, func(rows *sql.Rows) error {
		var propertyID id.ID
		var entry computedEntry
		var ready int64
		var dirty db.Flag
		if err := rows.Scan(&propertyID, &entry.fingerprint, &entry.epoch, &ready, &dirty); err != nil {
			return err
		}
		entry.ready, entry.dirty = ready == 1, bool(dirty)
		out[propertyID] = entry
		return nil
	})
	return out, err
}

// computedState is how the SQL engine can read the formulas and rollups of a database.
type computedState struct {
	// The properties whose stored values are all current, by how they read.
	usable map[id.ID]storedForm
	// Why each formula or rollup that is never stored is not.
	unstored map[id.ID]string
	// The job has work for the database: nil when every stored property is usable.
	stale *computedPayload
	// Some stored property waits for a full pass (a new fingerprint, or values not ready), not only for the drain
	// of marked rows.
	filling bool
}

// computedStateOf is the computedState of databaseID, whose properties are properties.
func computedStateOf(ctx context.Context, q db.Querier, databaseID id.ID, properties []Property) (computedState,
	error) {
	stored, unstored, err := storages(ctx, q, properties)
	if err != nil || len(stored) == 0 {
		return computedState{unstored: unstored}, err
	}
	entries, err := computedEntries(ctx, q, databaseID)
	if err != nil {
		return computedState{}, err
	}
	state := computedState{usable: map[id.ID]storedForm{}, unstored: unstored}
	for propertyID, s := range stored {
		entry, ok := entries[propertyID]
		switch {
		case !ok || entry.fingerprint != s.fingerprint:
			state.stale, state.filling = &computedPayload{DatabaseID: &databaseID}, true
		case !entry.ready || entry.dirty:
			state.filling = state.filling || !entry.ready
			if state.stale == nil {
				state.stale = &computedPayload{Drain: true}
			}
		default:
			state.usable[propertyID] = s.form
		}
	}
	return state, nil
}

// servedKey is a (row, property) pair whose value a fill read from the stored values.
type servedKey struct{ row, property id.ID }

// readStored puts into rows (rows of databaseID) the stored value of each formula and rollup that is current for
// the row, and returns those pairs.
func readStored(ctx context.Context, tx *sql.Tx, databaseID id.ID, properties []Property,
	rows []DatabaseRow) (map[servedKey]bool, error) {
	if len(rows) == 0 {
		return nil, nil
	}
	ready := map[id.ID]string{}
	if err := each(ctx, tx, "SELECT property_id, fingerprint FROM page_computed_properties "+
		"WHERE database_id = $1 AND ready = 1", []any{databaseID}, func(r *sql.Rows) error {
		var propertyID id.ID
		var fingerprint string
		if err := r.Scan(&propertyID, &fingerprint); err != nil {
			return err
		}
		ready[propertyID] = fingerprint
		return nil
	}); err != nil || len(ready) == 0 {
		return nil, err
	}
	stored, _, err := storages(ctx, tx, properties)
	if err != nil {
		return nil, err
	}
	var current []id.ID
	for propertyID, s := range stored {
		if ready[propertyID] == s.fingerprint {
			current = append(current, propertyID)
		}
	}
	if len(current) == 0 {
		return nil, nil
	}
	slices.SortFunc(current, func(a, b id.ID) int { return slices.Compare(a[:], b[:]) })
	index := make(map[id.ID]int, len(rows))
	for at, row := range rows {
		index[row.ID] = at
	}
	ids := make([]string, len(rows))
	for at, row := range rows {
		ids[at] = row.ID.String()
	}
	// A large read takes the database's values at once.
	batches := [][]string{nil}
	if len(ids) <= rowIDBatch*4 {
		batches = slices.Collect(slices.Chunk(ids, rowIDBatch))
	}
	served := map[servedKey]bool{}
	for _, batch := range batches {
		query := db.NewSqlBuilder("SELECT v.page_id, v.property_id, v.value_json FROM page_computed_values v " +
			"JOIN page_computed_properties p ON p.property_id = v.property_id AND p.epoch = v.epoch AND p.ready = 1 " +
			"JOIN pages ON pages.id = v.page_id AND pages.deleted_at IS NULL AND " + notTemplate + " " +
			"WHERE NOT EXISTS (SELECT 1 FROM page_computed_dirty d WHERE d.property_id = v.property_id " +
			"AND d.page_id = v.page_id) AND pages.parent_id = ").PushBind(databaseID).Push(" AND (")
		for at, propertyID := range current {
			if at > 0 {
				query.Push(" OR ")
			}
			query.Push("(v.property_id = ").PushBind(propertyID).Push(" AND p.fingerprint = ").
				PushBind(stored[propertyID].fingerprint).Push(")")
		}
		query.Push(")")
		if batch != nil {
			query.Push(" AND v.page_id IN (")
			list := query.Separated(", ")
			for _, rowID := range batch {
				list.PushBind(rowID)
			}
			query.Push(")")
		}
		if err := each(ctx, tx, query.SQL(), query.Args(), func(r *sql.Rows) error {
			var key servedKey
			var valueJSON sql.NullString
			if err := r.Scan(&key.row, &key.property, &valueJSON); err != nil {
				return err
			}
			at, ok := index[key.row]
			if !ok {
				return nil
			}
			if !valueJSON.Valid {
				delete(rows[at].Values, key.property.String())
			} else {
				value, err := decodeStored(valueJSON.String)
				if err != nil {
					return err
				}
				rows[at].Values[key.property.String()] = value
			}
			served[key] = true
			return nil
		}); err != nil {
			return nil, err
		}
	}
	return served, nil
}

// queueComputedIn queues the job in tx with payload, unless such a job is already queued.
func queueComputedIn(ctx context.Context, tx *sql.Tx, payload computedPayload, now timestamp.Millis) error {
	text, err := jsonx.Marshal(payload)
	if err != nil {
		return err
	}
	var queued db.Flag
	if err := tx.QueryRowContext(ctx, "SELECT EXISTS (SELECT 1 FROM jobs WHERE kind = $1 AND state = 'queued' "+
		"AND payload_json = $2)", ComputedValuesJob, string(text)).Scan(&queued); err != nil {
		return err
	}
	if queued {
		return nil
	}
	_, err = jobs.EnqueueIn(ctx, tx, jobs.NewJob(ComputedValuesKind(), text, now))
	return err
}

// queueComputedIfNeeded queues a drain of the job in tx when a write left marks or a property that is not ready.
func queueComputedIfNeeded(ctx context.Context, tx *sql.Tx, now timestamp.Millis) error {
	var needed db.Flag
	if err := tx.QueryRowContext(ctx, "SELECT EXISTS (SELECT 1 FROM page_computed_dirty) "+
		"OR EXISTS (SELECT 1 FROM page_computed_properties WHERE ready = 0)").Scan(&needed); err != nil || !needed {
		return err
	}
	return queueComputedIn(ctx, tx, computedPayload{Drain: true}, now)
}

// storeRowValues stores the values of every current stored formula and rollup of rowIDs (rows of databaseID that a
// write changed in tx) and clears their marks, so a read after the commit finds them current (spec 5.5: the row's
// own formulas in the write). It reads the row and its links only. Rows that are not live are skipped: the job
// drops their marks. Then it queues a drain when marks are left, such as the rows that link to rowIDs. The write
// must have changed the version or updated_at of each row (pageStamp): that is how a drain round that read a
// cleared mark knows to leave the row alone.
func storeRowValues(ctx context.Context, tx *sql.Tx, workspaceID, databaseID id.ID, rowIDs []id.ID,
	now timestamp.Millis) error {
	var stored db.Flag
	if err := tx.QueryRowContext(ctx, "SELECT EXISTS (SELECT 1 FROM page_computed_properties WHERE database_id = $1)",
		databaseID).Scan(&stored); err != nil {
		return err
	}
	if stored {
		properties, err := propertiesInTx(ctx, tx, databaseID)
		if err != nil {
			return err
		}
		// Only ready ones: no fill round of the job is under way for them, so none can write over these values.
		current, _, err := currentProperties(ctx, tx, databaseID, properties, ready)
		if err != nil {
			return err
		}
		if len(current) > 0 {
			ids := make([]string, len(rowIDs))
			for i, rowID := range rowIDs {
				ids[i] = rowID.String()
			}
			rows, err := computeRows(ctx, tx, workspaceID, databaseID, properties, ids)
			if err != nil {
				return err
			}
			logged := map[id.ID]bool{}
			for _, p := range current {
				values, err := valuesOf(p.property, rows, logged)
				if err != nil {
					return err
				}
				if len(values) == 0 {
					continue
				}
				if err := writeComputedValues(ctx, tx, p.property.ID, p.epoch, values); err != nil {
					return err
				}
				clear := db.NewSqlBuilder("DELETE FROM page_computed_dirty WHERE property_id = ").
					PushBind(p.property.ID).Push(" AND page_id IN (")
				list := clear.Separated(", ")
				for _, value := range values {
					list.PushBind(value.page)
				}
				clear.Push(")")
				if _, err := tx.ExecContext(ctx, clear.SQL(), clear.Args()...); err != nil {
					return err
				}
			}
		}
	}
	return queueComputedIfNeeded(ctx, tx, now)
}

// StoreRowValues is storeRowValues for a page whose title a write changed in tx, when it is a row of a database;
// else it only queues a drain for the marks the write left.
func StoreRowValues(ctx context.Context, tx *sql.Tx, pageID id.ID, now timestamp.Millis) error {
	var workspaceID, databaseID id.ID
	err := tx.QueryRowContext(ctx, "SELECT pages.workspace_id, parent.id FROM pages JOIN pages AS parent "+
		"ON parent.id = pages.parent_id AND parent.kind = 'database' WHERE pages.id = $1", pageID).
		Scan(&workspaceID, &databaseID)
	if isNoRows(err) {
		return queueComputedIfNeeded(ctx, tx, now)
	}
	if err != nil {
		return err
	}
	return storeRowValues(ctx, tx, workspaceID, databaseID, []id.ID{pageID}, now)
}

// queueStale queues the job after a read that found stale values (nil: none). A failure is logged: the read
// already computed the values it returned.
func (s *Store) queueStale(ctx context.Context, payload *computedPayload) {
	if payload == nil {
		return
	}
	tx, err := s.db.JobsTransaction(ctx)
	if err == nil {
		defer tx.Rollback()
		if err = queueComputedIn(ctx, tx, *payload, timestamp.Now()); err == nil {
			err = tx.Commit()
		}
	}
	if err != nil {
		slog.WarnContext(ctx, "could not queue the computed values job", "error", err)
	}
}

// ComputedValuesRun is what one run of the job did.
type ComputedValuesRun struct {
	// Values written.
	Values int
	// Write transactions, and the longest one.
	Transactions int
	Slowest      time.Duration
	// The properties whose timeout this run logged.
	logged map[id.ID]bool
	// The full pass of fillDatabase stored the rows up to fillAfter (in id order).
	fillDatabase id.ID
	fillAfter    string
	// beforeWrite runs between a round's read and its write transaction (tests).
	beforeWrite func()
}

func (r *ComputedValuesRun) wrote(values int, took time.Duration) {
	r.Values += values
	r.Transactions++
	r.Slowest = max(r.Slowest, took)
}

// RunComputedValuesJob syncs the fingerprints the payload names, then stores values until no property is not
// ready and no row is marked. A rerun after a stop goes on where it stopped.
func (s *Store) RunComputedValuesJob(ctx context.Context, payload json.RawMessage) (ComputedValuesRun, error) {
	run := ComputedValuesRun{logged: map[id.ID]bool{}}
	var input computedPayload
	if len(payload) > 0 {
		if err := json.Unmarshal(payload, &input); err != nil {
			return run, err
		}
	}
	var databases []id.ID
	switch {
	case input.DatabaseID != nil:
		databases = []id.ID{*input.DatabaseID}
	case !input.Drain:
		list, err := strings1(ctx, s.db.Pool(), "SELECT DISTINCT database_id FROM database_properties "+
			"WHERE type IN ('formula', 'rollup') UNION SELECT database_id FROM page_computed_properties")
		if err != nil {
			return run, err
		}
		for _, text := range list {
			databaseID, err := parseID(text)
			if err != nil {
				return run, err
			}
			databases = append(databases, databaseID)
		}
	}
	for _, databaseID := range databases {
		if err := s.syncComputed(ctx, databaseID, &run); err != nil {
			return run, err
		}
	}
	for {
		worked, err := s.fillComputed(ctx, &run)
		if err == nil && !worked {
			worked, err = s.drainComputed(ctx, &run)
		}
		if err != nil || !worked {
			return run, err
		}
	}
}

// computedDatabase is the workspace of databaseID; false when it is no database.
func (s *Store) computedDatabase(ctx context.Context, databaseID id.ID) (string, bool, error) {
	var workspaceText string
	err := s.db.Pool().QueryRowContext(ctx, "SELECT workspace_id FROM pages WHERE id = $1 AND kind = 'database'",
		databaseID).Scan(&workspaceText)
	if err == sql.ErrNoRows {
		return "", false, nil
	}
	return workspaceText, err == nil, err
}

// syncComputed writes the entries and sources of databaseID that its current config gives: a property whose
// fingerprint changed gets a new epoch and is not ready; a property that is no longer stored loses its entry and
// marks (its values stay, unread).
func (s *Store) syncComputed(ctx context.Context, databaseID id.ID, run *ComputedValuesRun) error {
	workspaceText, ok, err := s.computedDatabase(ctx, databaseID)
	if err != nil || !ok {
		return err
	}
	started := time.Now()
	tx, err := s.db.WorkspaceTransaction(ctx, workspaceText)
	if err != nil {
		return err
	}
	defer tx.Rollback()
	properties, err := propertiesInTx(ctx, tx, databaseID)
	if err != nil {
		return err
	}
	stored, _, err := storages(ctx, tx, properties)
	if err != nil {
		return err
	}
	entries, err := computedEntries(ctx, tx, databaseID)
	if err != nil {
		return err
	}
	changed := false
	now := timestamp.Now().Int64()
	for _, propertyID := range slices.SortedFunc(maps.Keys(stored), func(a, b id.ID) int {
		return slices.Compare(a[:], b[:])
	}) {
		s := stored[propertyID]
		entry, ok := entries[propertyID]
		if ok && entry.fingerprint == s.fingerprint {
			continue
		}
		changed = true
		if _, err := tx.ExecContext(ctx, "INSERT INTO page_computed_properties (property_id, database_id, "+
			"fingerprint, epoch, ready) VALUES ($1, $2, $3, $4, 0) ON CONFLICT (property_id) DO UPDATE SET "+
			"fingerprint = excluded.fingerprint, epoch = excluded.epoch, ready = 0", propertyID, databaseID,
			s.fingerprint, max(entry.epoch+1, now)); err != nil {
			return err
		}
		if _, err := tx.ExecContext(ctx, "DELETE FROM page_computed_sources WHERE property_id = $1",
			propertyID); err != nil {
			return err
		}
		for _, source := range s.sources {
			if _, err := tx.ExecContext(ctx, "INSERT INTO page_computed_sources (property_id, relation_key, side) "+
				"VALUES ($1, $2, $3)", propertyID, source.relationKey, source.side); err != nil {
				return err
			}
		}
	}
	for propertyID := range entries {
		if _, ok := stored[propertyID]; ok {
			continue
		}
		changed = true
		if err := dropEntry(ctx, tx, propertyID); err != nil {
			return err
		}
	}
	if !changed {
		return nil
	}
	if err := tx.Commit(); err != nil {
		return err
	}
	run.wrote(0, time.Since(started))
	return nil
}

// dropComputedEntry removes the entry, sources and marks of a stored property before its values go.
func (s *Store) dropComputedEntry(ctx context.Context, workspaceID, propertyID id.ID) error {
	tx, err := s.db.WorkspaceTransaction(ctx, workspaceID.String())
	if err != nil {
		return err
	}
	defer tx.Rollback()
	if err := dropEntry(ctx, tx, propertyID); err != nil {
		return err
	}
	return tx.Commit()
}

func dropEntry(ctx context.Context, tx *sql.Tx, propertyID id.ID) error {
	for _, table := range []string{"page_computed_properties", "page_computed_sources", "page_computed_dirty"} {
		if _, err := tx.ExecContext(ctx, "DELETE FROM "+table+" WHERE property_id = $1", propertyID); err != nil {
			return err
		}
	}
	return nil
}

func anyEntry(computedEntry) bool   { return true }
func ready(e computedEntry) bool    { return e.ready }
func notReady(e computedEntry) bool { return !e.ready }

// pendingProperty is a current stored property of a database, as the job read it.
type pendingProperty struct {
	property Property
	epoch    int64
}

// currentProperties is the stored properties of databaseID whose entry has the fingerprint the config gives and
// that pick takes, and whether some entry has another fingerprint (the database needs a sync).
func currentProperties(ctx context.Context, tx *sql.Tx, databaseID id.ID, properties []Property,
	pick func(computedEntry) bool) ([]pendingProperty, bool, error) {
	stored, _, err := storages(ctx, tx, properties)
	if err != nil {
		return nil, false, err
	}
	entries, err := computedEntries(ctx, tx, databaseID)
	if err != nil {
		return nil, false, err
	}
	var out []pendingProperty
	outdated := false
	for propertyID, entry := range entries {
		property := findProperty(properties, propertyID)
		s, isStored := stored[propertyID]
		if property == nil || !isStored || s.fingerprint != entry.fingerprint {
			outdated = true
			continue
		}
		if pick(entry) {
			out = append(out, pendingProperty{property: *property, epoch: entry.epoch})
		}
	}
	slices.SortFunc(out, func(a, b pendingProperty) int { return slices.Compare(a.property.ID[:], b.property.ID[:]) })
	return out, outdated, nil
}

// computeRows is the rows of ids (live rows of databaseID) with their computed values as every reader sees them:
// in UTC, and read by the database itself, which owns no page, so only teamspace pages count as readable.
func computeRows(ctx context.Context, tx *sql.Tx, workspaceID, databaseID id.ID, properties []Property,
	ids []string) ([]DatabaseRow, error) {
	rows, err := rowsAmong(ctx, tx, databaseID, ids)
	if err != nil {
		return nil, err
	}
	scope := UTCScope(workspaceID, databaseID)
	if _, err := fillAt(ctx, tx, scope, databaseID, properties, rows, 0, false); err != nil {
		return nil, err
	}
	return rows, nil
}

// pageValue is the stored value of one page.
type pageValue struct {
	page  string
	value storedValue
}

// valuesOf is the stored values of property in rows. A value that ran out of time is stored as that error, so a
// slow formula cannot keep its property from being ready; it is logged once per property.
func valuesOf(property Property, rows []DatabaseRow, logged map[id.ID]bool) ([]pageValue, error) {
	out := make([]pageValue, 0, len(rows))
	key := property.ID.String()
	for _, row := range rows {
		raw, present := row.Values[key]
		if failure, ok := raw.(map[string]any); ok && failure["error"] == formulaTooSlow && !logged[property.ID] {
			logged[property.ID] = true
			slog.Warn("a formula ran out of time: its stored value is the error", "property_id", property.ID,
				"row_id", row.ID)
		}
		value, err := storedValueOf(property, raw, present)
		if err != nil {
			return nil, err
		}
		out = append(out, pageValue{page: row.ID.String(), value: value})
	}
	return out, nil
}

// fillComputed is one round of the full pass: up to computedBatch live rows of one database that lack a value
// of the epoch of a property that is not ready; when none lacks one, the properties become ready.
func (s *Store) fillComputed(ctx context.Context, run *ComputedValuesRun) (bool, error) {
	var databaseText, workspaceText string
	err := s.db.Pool().QueryRowContext(ctx, "SELECT p.database_id, pages.workspace_id FROM page_computed_properties p "+
		"JOIN pages ON pages.id = p.database_id WHERE p.ready = 0 ORDER BY p.database_id LIMIT 1").
		Scan(&databaseText, &workspaceText)
	if err == sql.ErrNoRows {
		return false, nil
	}
	if err != nil {
		return false, err
	}
	databaseID, err := parseID(databaseText)
	if err != nil {
		return false, err
	}
	workspaceID, err := parseID(workspaceText)
	if err != nil {
		return false, err
	}
	read, err := s.db.Transaction(ctx)
	if err != nil {
		return false, err
	}
	defer read.Rollback()
	properties, err := propertiesInTx(ctx, read, databaseID)
	if err != nil {
		return false, err
	}
	pending, outdated, err := currentProperties(ctx, read, databaseID, properties, notReady)
	if err != nil {
		return false, err
	}
	if outdated || len(pending) == 0 {
		read.Rollback()
		return true, s.syncComputed(ctx, databaseID, run)
	}
	if run.fillDatabase != databaseID {
		run.fillDatabase, run.fillAfter = databaseID, ""
	}
	// Each round goes on after the last row of the one before, so a round reads its own rows only. The rows of
	// the database bind with their workspace, so the round walks the database's rows in id order on SQLite.
	lacking := db.NewSqlBuilder("SELECT pages.id FROM pages WHERE pages.workspace_id = ").PushBind(workspaceID).
		Push(" AND pages.parent_id = ").PushBind(databaseID).Push(" AND pages.deleted_at IS NULL AND pages.id > ").
		PushBind(run.fillAfter).Push(" AND " + notTemplate + " AND (")
	lackingValue(lacking, pending)
	lacking.Push(") ORDER BY pages.id LIMIT ").PushBind(int64(computedBatch))
	ids, err := strings1(ctx, read, lacking.SQL(), lacking.Args()...)
	if err != nil {
		return false, err
	}
	if len(ids) == 0 && run.fillAfter != "" {
		// A row before the cursor (a new or restored one) can lack a value: one more pass from the start.
		run.fillAfter = ""
		return true, nil
	}
	if len(ids) == 0 {
		read.Rollback()
		return true, s.markReady(ctx, run, workspaceText, workspaceID, databaseID, pending)
	}
	run.fillAfter = ids[len(ids)-1]
	rows, err := computeRows(ctx, read, workspaceID, databaseID, properties, ids)
	if err != nil {
		return false, err
	}
	values := make([][]pageValue, len(pending))
	for at, p := range pending {
		if values[at], err = valuesOf(p.property, rows, run.logged); err != nil {
			return false, err
		}
	}
	stamps := map[string]pageStamp{}
	for _, row := range rows {
		stamps[row.ID.String()] = pageStamp{row.Version, row.UpdatedAt}
	}
	read.Rollback()
	if run.beforeWrite != nil {
		run.beforeWrite()
	}
	started := time.Now()
	tx, err := s.db.WorkspaceTransaction(ctx, workspaceText)
	if err != nil {
		return false, err
	}
	defer tx.Rollback()
	// A row trashed, purged or written since the read keeps no value of this round: a write stored its own
	// values, and a pass from the start finds a row that still lacks one.
	now, err := pageStamps(ctx, tx, ids)
	if err != nil {
		return false, err
	}
	written := 0
	for at, p := range pending {
		values[at] = slices.DeleteFunc(values[at], func(value pageValue) bool {
			stamp, live := now[value.page]
			return !live || stamp != stamps[value.page]
		})
		var epoch int64
		err := tx.QueryRowContext(ctx, "SELECT epoch FROM page_computed_properties WHERE property_id = $1",
			p.property.ID).Scan(&epoch)
		if err == sql.ErrNoRows || err == nil && epoch != p.epoch {
			continue
		}
		if err != nil {
			return false, err
		}
		if err := writeComputedValues(ctx, tx, p.property.ID, p.epoch, values[at]); err != nil {
			return false, err
		}
		written += len(values[at])
	}
	if err := tx.Commit(); err != nil {
		return false, err
	}
	run.wrote(written, time.Since(started))
	return true, nil
}

// markReady makes each property of pending ready when no live row of databaseID lacks a value of its epoch. The
// check reads every row of the database, so each property has a transaction of its own.
func (s *Store) markReady(ctx context.Context, run *ComputedValuesRun, workspaceText string, workspaceID,
	databaseID id.ID, pending []pendingProperty) error {
	for _, p := range pending {
		started := time.Now()
		tx, err := s.db.WorkspaceTransaction(ctx, workspaceText)
		if err != nil {
			return err
		}
		ready := db.NewSqlBuilder("UPDATE page_computed_properties SET ready = 1 WHERE property_id = ").
			PushBind(p.property.ID).Push(" AND epoch = ").PushBind(p.epoch).
			Push(" AND NOT EXISTS (SELECT 1 FROM pages WHERE pages.workspace_id = ").PushBind(workspaceID).
			Push(" AND pages.parent_id = ").PushBind(databaseID).
			Push(" AND pages.deleted_at IS NULL AND " + notTemplate + " AND ")
		lackingValue(ready, []pendingProperty{p})
		ready.Push(")")
		if _, err := tx.ExecContext(ctx, ready.SQL(), ready.Args()...); err != nil {
			tx.Rollback()
			return err
		}
		if err := tx.Commit(); err != nil {
			return err
		}
		run.wrote(0, time.Since(started))
	}
	return nil
}

// lackingValue is the condition that pages lacks a value of the epoch of one of pending.
func lackingValue(b *db.SqlBuilder, pending []pendingProperty) {
	for at, p := range pending {
		if at > 0 {
			b.Push(" OR ")
		}
		b.Push("NOT EXISTS (SELECT 1 FROM page_computed_values v WHERE v.page_id = pages.id AND v.property_id = ").
			PushBind(p.property.ID).Push(" AND v.epoch = ").PushBind(p.epoch).Push(")")
	}
}

// computedMark is a row of page_computed_dirty as the job read it.
type computedMark struct {
	property, page string
	generation     int64
}

// drainComputed is one round of the drain: up to computedBatch marks of one database, recomputed; a mark is
// cleared, and its value written, only when its generation is the one the round read. Marks of a property with no
// entry, and of a page that is no live row, are dropped with its value.
func (s *Store) drainComputed(ctx context.Context, run *ComputedValuesRun) (bool, error) {
	var marks []computedMark
	var group *sql.NullString
	err := each(ctx, s.db.Pool(), "SELECT d.property_id, d.page_id, d.generation, p.database_id "+
		"FROM page_computed_dirty d LEFT JOIN page_computed_properties p ON p.property_id = d.property_id "+
		"ORDER BY d.property_id, d.page_id LIMIT $1", []any{int64(computedBatch)}, func(r *sql.Rows) error {
		var mark computedMark
		var database sql.NullString
		if err := r.Scan(&mark.property, &mark.page, &mark.generation, &database); err != nil {
			return err
		}
		if group == nil {
			group = &database
		}
		if database == *group {
			marks = append(marks, mark)
		}
		return nil
	})
	if err != nil || len(marks) == 0 {
		return false, err
	}
	if !group.Valid {
		// Marks of properties that are no longer stored, in no known workspace.
		tx, err := s.db.ImmediateTransaction(ctx)
		if err != nil {
			return false, err
		}
		defer tx.Rollback()
		for _, mark := range marks {
			if _, err := tx.ExecContext(ctx, "DELETE FROM page_computed_dirty WHERE property_id = $1 "+
				"AND page_id = $2 AND generation = $3", mark.property, mark.page, mark.generation); err != nil {
				return false, err
			}
		}
		return true, tx.Commit()
	}
	databaseID, err := parseID(group.String)
	if err != nil {
		return false, err
	}
	workspaceText, ok, err := s.computedDatabase(ctx, databaseID)
	if err != nil || !ok {
		return false, err
	}
	workspaceID, err := parseID(workspaceText)
	if err != nil {
		return false, err
	}
	read, err := s.db.Transaction(ctx)
	if err != nil {
		return false, err
	}
	defer read.Rollback()
	properties, err := propertiesInTx(ctx, read, databaseID)
	if err != nil {
		return false, err
	}
	current, outdated, err := currentProperties(ctx, read, databaseID, properties, anyEntry)
	if err != nil {
		return false, err
	}
	if outdated {
		read.Rollback()
		return true, s.syncComputed(ctx, databaseID, run)
	}
	var pages []string
	for _, mark := range marks {
		if !slices.Contains(pages, mark.page) {
			pages = append(pages, mark.page)
		}
	}
	rows, err := computeRows(ctx, read, workspaceID, databaseID, properties, pages)
	if err != nil {
		return false, err
	}
	live := map[string]bool{}
	stamps := map[string]pageStamp{}
	for _, row := range rows {
		live[row.ID.String()] = true
		stamps[row.ID.String()] = pageStamp{row.Version, row.UpdatedAt}
	}
	byProperty := map[string]map[string]storedValue{}
	for _, p := range current {
		values, err := valuesOf(p.property, rows, run.logged)
		if err != nil {
			return false, err
		}
		byProperty[p.property.ID.String()] = map[string]storedValue{}
		for _, value := range values {
			byProperty[p.property.ID.String()][value.page] = value.value
		}
	}
	read.Rollback()
	started := time.Now()
	tx, err := s.db.WorkspaceTransaction(ctx, workspaceText)
	if err != nil {
		return false, err
	}
	defer tx.Rollback()
	epochs := map[string]int64{}
	for _, p := range current {
		epochs[p.property.ID.String()] = p.epoch
	}
	// A write that stored a row's own values since the read (storeRowValues) also changed the row: its mark may
	// be a new one with the generation the round read, so the round leaves that row to the next one.
	now, err := pageStamps(ctx, tx, pages)
	if err != nil {
		return false, err
	}
	write := map[string][]pageValue{}
	for _, mark := range marks {
		if live[mark.page] && now[mark.page] != stamps[mark.page] {
			continue
		}
		result, err := tx.ExecContext(ctx, "DELETE FROM page_computed_dirty WHERE property_id = $1 AND page_id = $2 "+
			"AND generation = $3", mark.property, mark.page, mark.generation)
		if err != nil {
			return false, err
		}
		if cleared, err := result.RowsAffected(); err != nil || cleared == 0 {
			// Marked again since the read: the next round computes it.
			if err != nil {
				return false, err
			}
			continue
		}
		value, computed := byProperty[mark.property][mark.page]
		if !live[mark.page] || !computed {
			if _, err := tx.ExecContext(ctx, "DELETE FROM page_computed_values WHERE property_id = $1 "+
				"AND page_id = $2", mark.property, mark.page); err != nil {
				return false, err
			}
			continue
		}
		write[mark.property] = append(write[mark.property], pageValue{page: mark.page, value: value})
	}
	written := 0
	for _, property := range slices.Sorted(maps.Keys(write)) {
		propertyID, err := parseID(property)
		if err != nil {
			return false, err
		}
		if err := writeComputedValues(ctx, tx, propertyID, epochs[property], write[property]); err != nil {
			return false, err
		}
		written += len(write[property])
	}
	if err := tx.Commit(); err != nil {
		return false, err
	}
	run.wrote(written, time.Since(started))
	return true, nil
}

// pageStamp is what changes on every write to a row's values or title.
type pageStamp struct {
	version   uint64
	updatedAt timestamp.Millis
}

// pageStamps is the pageStamp of each live page of pages.
func pageStamps(ctx context.Context, tx *sql.Tx, pages []string) (map[string]pageStamp, error) {
	out := map[string]pageStamp{}
	for batch := range slices.Chunk(pages, rowIDBatch) {
		query := db.NewSqlBuilder("SELECT id, version, updated_at FROM pages WHERE deleted_at IS NULL AND id IN (")
		list := query.Separated(", ")
		for _, page := range batch {
			list.PushBind(page)
		}
		query.Push(")")
		if err := each(ctx, tx, query.SQL(), query.Args(), func(r *sql.Rows) error {
			var page string
			var stamp pageStamp
			if err := r.Scan(&page, &stamp.version, &stamp.updatedAt); err != nil {
				return err
			}
			out[page] = stamp
			return nil
		}); err != nil {
			return nil, err
		}
	}
	return out, nil
}

// writeComputedValues replaces the stored values of property for the pages of values, at epoch, with multi-row
// statements.
func writeComputedValues(ctx context.Context, tx *sql.Tx, propertyID id.ID, epoch int64, values []pageValue) error {
	for batch := range slices.Chunk(values, computedBatch) {
		upsert := db.NewSqlBuilder("INSERT INTO page_computed_values (page_id, property_id, value_json, text_json, " +
			"num_key, text_key, date_key, date_end_key, date_day, epoch) VALUES ")
		clear := db.NewSqlBuilder("DELETE FROM page_computed_items WHERE property_id = ").PushBind(propertyID).
			Push(" AND page_id IN (")
		var items [][3]any
		for at, item := range batch {
			k := item.value.keys
			if at > 0 {
				upsert.Push(", ")
				clear.Push(", ")
			}
			clear.PushBind(item.page)
			upsert.Push("(")
			for column, value := range []any{item.page, propertyID, nullable(item.value.valueJSON),
				nullable(item.value.textJSON), nullable(k.num), nullable(k.text), nullable(k.date),
				nullable(k.dateEnd), nullable(k.dateDay), epoch} {
				if column > 0 {
					upsert.Push(", ")
				}
				upsert.PushBind(value)
			}
			upsert.Push(")")
			for position, text := range k.items {
				items = append(items, [3]any{item.page, int64(position), text})
			}
		}
		upsert.Push(" ON CONFLICT (page_id, property_id) DO UPDATE SET value_json = excluded.value_json, " +
			"text_json = excluded.text_json, num_key = excluded.num_key, text_key = excluded.text_key, " +
			"date_key = excluded.date_key, date_end_key = excluded.date_end_key, date_day = excluded.date_day, " +
			"epoch = excluded.epoch")
		clear.Push(")")
		for _, statement := range []*db.SqlBuilder{upsert, clear} {
			if _, err := tx.ExecContext(ctx, statement.SQL(), statement.Args()...); err != nil {
				return err
			}
		}
		for chunk := range slices.Chunk(items, itemBatch) {
			insert := db.NewSqlBuilder("INSERT INTO page_computed_items (page_id, property_id, position, item) VALUES ")
			for at, item := range chunk {
				if at > 0 {
					insert.Push(", ")
				}
				insert.Push("(").PushBind(item[0]).Push(", ").PushBind(propertyID).Push(", ").PushBind(item[1]).
					Push(", ").PushBind(item[2]).Push(")")
			}
			if _, err := tx.ExecContext(ctx, insert.SQL(), insert.Args()...); err != nil {
				return err
			}
		}
	}
	return nil
}
