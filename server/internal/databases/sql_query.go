package databases

// The SQL engine of a view query (spec 2026-11-24 "database rows at scale", 5.3 and 9.18): renders a sqlPlan
// with bound values, counts the matching rows, and reads the ids of one keyset page. The caller loads those rows
// and their computed values. The cursor holds the memory engine's RowKey of the page's last row; each sort binds
// it as its key column compares (sqlSort.cursorValue).

import (
	"context"
	"database/sql"
	"fmt"
	"time"

	"github.com/coollabsio/orbit/server/internal/platform/db"
	"github.com/coollabsio/orbit/server/internal/platform/id"
)

// readFacts reads what plan needs to know about the stored values of the properties the query sorts, counts and
// places: the span of the dates (only in a zone that is not UTC) and the most people of one person value.
func readFacts(ctx context.Context, q db.Querier, properties []Property, stored map[id.ID]storedForm,
	sorts []ViewSort, calcs []footerCalc, place *placement, location *time.Location) (planFacts, error) {
	facts := planFacts{dateSpans: map[id.ID][2]int64{}, mostPeople: map[id.ID]int{}}
	var dates, people []*Property
	for _, sort := range sorts {
		if property := findProperty(properties, sort.PropertyID); property != nil {
			dates = append(dates, property)
			people = append(people, property)
		}
	}
	for _, calc := range calcs {
		dates = append(dates, findProperty(properties, calc.property.ID))
	}
	if place != nil {
		dates = append(dates, place.start, place.end)
	}
	if location != time.UTC {
		for _, property := range dates {
			if property == nil || property.Kind.Type != TypeDate {
				continue
			}
			if _, ok := facts.dateSpans[property.ID]; ok {
				continue
			}
			table := "page_property_values"
			if _, ok := stored[property.ID]; ok {
				table = "page_computed_values"
			}
			var low, high sql.NullInt64
			if err := q.QueryRowContext(ctx, "SELECT MIN(date_key), MAX(COALESCE(date_end_key, date_key)) "+
				"FROM "+table+" WHERE property_id = $1", property.ID).Scan(&low, &high); err != nil {
				return planFacts{}, err
			}
			if low.Valid && high.Valid {
				facts.dateSpans[property.ID] = [2]int64{low.Int64, high.Int64}
			}
		}
	}
	for _, property := range people {
		if property.Kind.Type != TypePerson {
			continue
		}
		var most int64
		if err := q.QueryRowContext(ctx, "SELECT CAST(COALESCE(MAX(q.n), 0) AS BIGINT) FROM (SELECT COUNT(*) AS n "+
			"FROM page_property_items WHERE property_id = $1 GROUP BY page_id) q", property.ID).Scan(&most); err != nil {
			return planFacts{}, err
		}
		facts.mostPeople[property.ID] = int(most)
	}
	return facts, nil
}

// sqlRun is a plan on one database.
type sqlRun struct {
	backend     db.Backend
	workspaceID id.ID
	databaseID  id.ID
	plan        *sqlPlan
}

// from is FROM pages with the first joins value joins and an item join g0, g1, … for each of items, and the rows
// of the database that pass cond.
func (r sqlRun) from(b *db.SqlBuilder, joins int, items []id.ID, cond sqlFrag) {
	b.Push("FROM pages")
	for at, property := range r.plan.joins[:joins] {
		table := "page_property_values"
		if _, ok := r.plan.stored[property]; ok {
			table = "page_computed_values"
		}
		b.Push(fmt.Sprintf(" LEFT JOIN %s v%d ON v%d.page_id = pages.id AND v%d.property_id = ",
			table, at, at, at)).PushBind(property.String())
	}
	for at, property := range items {
		b.Push(fmt.Sprintf(" LEFT JOIN page_property_items g%d ON g%d.page_id = pages.id AND g%d.property_id = ",
			at, at, at)).PushBind(property.String())
	}
	b.Push(" WHERE pages.workspace_id = ").PushBind(r.workspaceID).Push(" AND pages.parent_id = ").
		PushBind(r.databaseID).Push(" AND pages.deleted_at IS NULL AND " + notTemplate + " AND ")
	cond.render(b)
}

// filtered is from with every value join and the plan's filter.
func (r sqlRun) filtered(b *db.SqlBuilder) { r.from(b, len(r.plan.joins), nil, r.plan.filter) }

func (r sqlRun) count(ctx context.Context, q db.Querier, b *db.SqlBuilder) (int, error) {
	var n int64
	err := q.QueryRowContext(ctx, b.SQL(), b.Args()...).Scan(&n)
	return int(n), err
}

// aggregates are what one scan of the rows that pass the filter gives besides their ids: the total first, then
// the aggregates of each footer calculation that needs no query of its own (folded).
type aggregates struct {
	exprs []sqlFrag
	// at: per calculation of the plan, the index of its first aggregate; -1 when it runs its own query.
	at     []int
	values []sql.NullFloat64
}

// aggregatesOf is the total, and with footers the folded aggregates of the plan's calculations.
func (r sqlRun) aggregatesOf(footers bool) aggregates {
	a := aggregates{exprs: []sqlFrag{sqlText("COUNT(*)")}}
	for _, calc := range r.plan.calcs {
		at := -1
		if exprs := r.folded(calc); footers && exprs != nil {
			at = len(a.exprs)
			a.exprs = append(a.exprs, exprs...)
		}
		a.at = append(a.at, at)
	}
	return a
}

func (a aggregates) total() int { return int(a.values[0].Float64) }

// folded is the aggregates over the filtered rows that answer calc, nil when calc runs its own query (calculation
// reads them in this order). A sum or an average is folded as the SQL sum and a check that it is exact (every
// number an integer, and the count times the largest magnitude at most 2^53): then the sum is the same in every
// order, so it is the memory engine's sum in row order. Otherwise numbers reads every number.
func (r sqlRun) folded(calc sqlCalc) []sqlFrag {
	key := fmt.Sprintf("v%d.num_key", calc.at)
	switch {
	case calc.kind == calcCount:
		cond := sqlText("SUM(CASE WHEN ")
		cond.add(calc.cond)
		cond.push(" THEN 1 ELSE 0 END)")
		return []sqlFrag{cond}
	case calc.kind == calcNumbers && (calc.function == "min" || calc.function == "max" || calc.function == "range"):
		return []sqlFrag{sqlText("MIN(" + key + ")"), sqlText("MAX(" + key + ")")}
	case calc.kind == calcNumbers && (calc.function == "sum" || calc.function == "average"):
		integral := "CAST(" + key + " AS INTEGER)"
		if r.backend == db.Postgres {
			integral = "trunc(" + key + ")"
		}
		return []sqlFrag{sqlText("COUNT(" + key + ")"), sqlText("SUM(" + key + ")"), sqlText("MAX(ABS(" + key + "))"),
			sqlText("MIN(CASE WHEN " + key + " = " + integral + " THEN 1 ELSE 0 END)")}
	}
	return nil
}

// counted runs the aggregates of a over the filtered rows.
func (r sqlRun) counted(ctx context.Context, q db.Querier, a *aggregates) error {
	b := db.NewSqlBuilder("SELECT ")
	for at, expr := range a.exprs {
		if at > 0 {
			b.Push(", ")
		}
		expr.render(b)
	}
	b.Push(" ")
	if len(a.exprs) == 1 {
		r.from(b, r.plan.filterJoins, nil, r.plan.filter)
	} else {
		r.filtered(b)
	}
	a.values = make([]sql.NullFloat64, len(a.exprs))
	targets := make([]any, len(a.values))
	for i := range a.values {
		targets[i] = &a.values[i]
	}
	return q.QueryRowContext(ctx, b.SQL(), b.Args()...).Scan(targets...)
}

// page is the ids of the rows after after in sort order, at most limit, and whether more follow, and fills the
// values of a. With sorts the page query reads every filtered row anyway, so it gives a as window aggregates of
// the same scan; without sorts it reads rows in position order up to the limit, and a is a query of its own
// unless the caller already filled it.
// after must fit the plan's sorts (ErrInvalidCursor).
func (r sqlRun) page(ctx context.Context, q db.Querier, after *RowKey, limit int, a *aggregates) ([]string, bool,
	error) {
	windowed := len(r.plan.sorts) > 0
	if !windowed && a.values == nil {
		if err := r.counted(ctx, q, a); err != nil {
			return nil, false, err
		}
	}
	b := db.NewSqlBuilder("SELECT q.id")
	if windowed {
		for at := range a.exprs {
			b.Push(fmt.Sprintf(", q.a%d", at))
		}
	}
	b.Push(" FROM (SELECT pages.id AS id, pages.position AS position")
	for at, sort := range r.plan.sorts {
		b.Push(", ")
		sort.key.render(b)
		b.Push(fmt.Sprintf(" AS k%d", at))
	}
	if windowed {
		for at, expr := range a.exprs {
			b.Push(", ")
			expr.render(b)
			b.Push(fmt.Sprintf(" OVER () AS a%d", at))
		}
	}
	b.Push(" ")
	r.filtered(b)
	b.Push(") q")
	if after != nil {
		if len(after.Keys) != len(r.plan.sorts) {
			return nil, false, ErrInvalidCursor
		}
		b.Push(" WHERE ")
		if !r.keyset(b, after, 0) {
			return nil, false, ErrInvalidCursor
		}
	}
	b.Push(" ORDER BY ")
	for at, sort := range r.plan.sorts {
		direction := ""
		if sort.descending {
			direction = " DESC"
		}
		b.Push(fmt.Sprintf("(q.k%d IS NULL), q.k%d%s, ", at, at, direction))
	}
	b.Push("q.position, q.id LIMIT ").PushBind(int64(limit + 1))
	var ids []string
	values := make([]sql.NullFloat64, len(a.exprs))
	targets := []any{nil}
	if windowed {
		for i := range values {
			targets = append(targets, &values[i])
		}
	}
	err := each(ctx, q, b.SQL(), b.Args(), func(rows *sql.Rows) error {
		var rowID string
		targets[0] = &rowID
		if err := rows.Scan(targets...); err != nil {
			return err
		}
		ids = append(ids, rowID)
		return nil
	})
	if err != nil {
		return nil, false, err
	}
	switch {
	case !windowed:
	case len(ids) > 0 || after == nil:
		// Without a row on the first page no row passes the filter: every aggregate is of no rows (NULL).
		a.values = values
	default:
		// No row after the cursor carries the total.
		if err := r.counted(ctx, q, a); err != nil {
			return nil, false, err
		}
	}
	if len(ids) > limit {
		return ids[:limit], true, nil
	}
	return ids, false, nil
}

// keyset is the rows after after in the order of the sorts from from on, then position and id. An empty key
// sorts last in both directions. false: a key of after does not fit its sort.
func (r sqlRun) keyset(b *db.SqlBuilder, after *RowKey, from int) bool {
	if from == len(r.plan.sorts) {
		b.Push("(q.position > ").PushBind(after.Position).Push(" OR (q.position = ").PushBind(after.Position).
			Push(" AND q.id > ").PushBind(after.ID.String()).Push("))")
		return true
	}
	sort := r.plan.sorts[from]
	value, ok := sort.cursorValue(after.Keys[from])
	if !ok {
		return false
	}
	key := fmt.Sprintf("q.k%d", from)
	if value == nil {
		b.Push("(" + key + " IS NULL AND ")
		ok = r.keyset(b, after, from+1)
		b.Push(")")
		return ok
	}
	beyond := ">"
	if sort.descending {
		beyond = "<"
	}
	b.Push("(" + key + " IS NULL OR " + key + " " + beyond + " ").PushBind(value).Push(" OR (" + key + " = ").
		PushBind(value).Push(" AND ")
	ok = r.keyset(b, after, from+1)
	b.Push("))")
	return ok
}

// groupCounts is the filtered rows per column, per lane, and per (column, lane); nil is "No <property>".
type groupCounts struct {
	columns map[string]uint64
	lanes   map[string]uint64
	cells   map[[2]string]uint64
}

func (r sqlRun) groupCounts(ctx context.Context, q db.Querier) (groupCounts, error) {
	counts := groupCounts{columns: map[string]uint64{}, lanes: map[string]uint64{}, cells: map[[2]string]uint64{}}
	err := r.countBy(ctx, q, []*groupExpr{r.plan.columns}, func(keys []*string, n uint64) {
		counts.columns[groupKey(keys[0])] += n
	})
	if err != nil || r.plan.lanes == nil {
		return counts, err
	}
	if err := r.countBy(ctx, q, []*groupExpr{r.plan.lanes}, func(keys []*string, n uint64) {
		counts.lanes[groupKey(keys[0])] += n
	}); err != nil {
		return counts, err
	}
	err = r.countBy(ctx, q, []*groupExpr{r.plan.columns, r.plan.lanes}, func(keys []*string, n uint64) {
		counts.cells[[2]string{groupKey(keys[0]), groupKey(keys[1])}] += n
	})
	return counts, err
}

// countBy is the filtered rows per group of each of keys; a row is in one group per item of a multi-select or
// person value, else in one group.
func (r sqlRun) countBy(ctx context.Context, q db.Querier, keys []*groupExpr, add func([]*string, uint64)) error {
	columns := "q.c0"
	if len(keys) == 2 {
		columns = "q.c0, q.c1"
	}
	b := db.NewSqlBuilder("SELECT " + columns + ", CAST(COUNT(*) AS BIGINT) AS n FROM (SELECT ")
	var items []id.ID
	for at, key := range keys {
		if at > 0 {
			b.Push(", ")
		}
		if key.items != nil {
			b.Push(fmt.Sprintf("g%d.item", len(items)))
			items = append(items, *key.items)
		} else {
			key.expr.render(b)
		}
		b.Push(fmt.Sprintf(" AS c%d", at))
	}
	b.Push(" ")
	r.from(b, len(r.plan.joins), items, r.plan.filter)
	b.Push(") q GROUP BY " + columns)
	return each(ctx, q, b.SQL(), b.Args(), func(rows *sql.Rows) error {
		group := make([]sql.NullString, len(keys))
		var n int64
		targets := make([]any, 0, len(keys)+1)
		for i := range group {
			targets = append(targets, &group[i])
		}
		if err := rows.Scan(append(targets, &n)...); err != nil {
			return err
		}
		out := make([]*string, len(keys))
		for i, g := range group {
			if g.Valid {
				out[i] = &g.String
			}
		}
		add(out, uint64(n))
		return nil
	})
}

// calculation is the footer result of calc over total filtered rows; folded is its aggregates (folded), nil when
// it was not folded.
func (r sqlRun) calculation(ctx context.Context, q db.Querier, calc sqlCalc, total int,
	folded []sql.NullFloat64) (CalculationResult, error) {
	if folded != nil {
		if result, ok := foldedResult(calc, total, folded); ok {
			return result, nil
		}
	}
	itemsOf := func(distinct string) (int, error) {
		table := "page_property_items"
		if calc.computed {
			table = "page_computed_items"
		}
		b := db.NewSqlBuilder("SELECT CAST(COUNT(" + distinct + "i.item) AS BIGINT) FROM " + table + " i " +
			"WHERE i.property_id = ").PushBind(calc.property.String()).Push(" AND i.page_id IN (SELECT pages.id ")
		r.filtered(b)
		b.Push(")")
		return r.count(ctx, q, b)
	}
	var count int
	var err error
	switch calc.kind {
	case calcRows:
		count = total
	case calcCount:
		b := db.NewSqlBuilder("SELECT CAST(COUNT(*) AS BIGINT) ")
		r.filtered(b)
		b.Push(" AND ")
		calc.cond.render(b)
		count, err = r.count(ctx, q, b)
	case calcItems:
		count, err = itemsOf("")
	case calcDistinctItems:
		count, err = itemsOf("DISTINCT ")
	case calcDistinct:
		b := db.NewSqlBuilder("SELECT CAST(COUNT(*) AS BIGINT) FROM (SELECT DISTINCT ")
		calc.expr.render(b)
		b.Push(" ")
		r.filtered(b)
		b.Push(" AND ")
		calc.cond.render(b)
		b.Push(") q")
		count, err = r.count(ctx, q, b)
	case calcNumbers:
		numbers, err := r.numbers(ctx, q, calc)
		if err != nil {
			return CalculationResult{}, err
		}
		return CalculationResult{Raw: numeric(calc.function, numbers)}, nil
	case calcDates:
		return r.dates(ctx, q, calc)
	case calcNothing:
		switch calc.function {
		case "sum", "average", "median", "min", "max", "range":
			return CalculationResult{Raw: numeric(calc.function, nil)}, nil
		case "earliest_date", "latest_date", "date_range":
			return CalculationResult{}, nil
		}
	}
	if err != nil {
		return CalculationResult{}, err
	}
	return tallyResult(calc.function, total, count), nil
}

// foldedResult is the result of calc from its aggregates; false when they do not give it exactly (a sum that is
// not exact).
func foldedResult(calc sqlCalc, total int, values []sql.NullFloat64) (CalculationResult, bool) {
	if calc.kind == calcCount {
		return tallyResult(calc.function, total, int(values[0].Float64)), true
	}
	if calc.function == "min" || calc.function == "max" || calc.function == "range" {
		var numbers []float64
		if values[0].Valid && values[1].Valid {
			numbers = []float64{values[0].Float64, values[1].Float64}
		}
		return CalculationResult{Raw: numeric(calc.function, numbers)}, true
	}
	count, sum, largest, integral := values[0].Float64, values[1].Float64, values[2].Float64, values[3].Float64
	if count == 0 {
		return CalculationResult{Raw: numeric(calc.function, nil)}, true
	}
	if integral != 1 || count*largest > 1<<53 {
		return CalculationResult{}, false
	}
	if calc.function == "sum" {
		return CalculationResult{Raw: numeric("sum", []float64{sum})}, true
	}
	return CalculationResult{Raw: average(sum, int(count))}, true
}

// numbers is what a number function reads: the smallest and the largest for min, max and range, else every
// number, in stored row order for sum (so the float sum is the memory engine's).
func (r sqlRun) numbers(ctx context.Context, q db.Querier, calc sqlCalc) ([]float64, error) {
	key := fmt.Sprintf("v%d.num_key", calc.at)
	var numbers []float64
	if calc.function == "min" || calc.function == "max" || calc.function == "range" {
		b := db.NewSqlBuilder("SELECT MIN(" + key + "), MAX(" + key + ") ")
		r.filtered(b)
		var low, high sql.NullFloat64
		if err := q.QueryRowContext(ctx, b.SQL(), b.Args()...).Scan(&low, &high); err != nil {
			return nil, err
		}
		if low.Valid && high.Valid {
			numbers = []float64{low.Float64, high.Float64}
		}
		return numbers, nil
	}
	b := db.NewSqlBuilder("SELECT " + key + " ")
	r.filtered(b)
	b.Push(" AND " + key + " IS NOT NULL ORDER BY ")
	if calc.function == "sum" {
		b.Push("pages.position, pages.id")
	} else {
		b.Push(key)
	}
	err := each(ctx, q, b.SQL(), b.Args(), func(rows *sql.Rows) error {
		var number float64
		if err := rows.Scan(&number); err != nil {
			return err
		}
		numbers = append(numbers, number)
		return nil
	})
	return numbers, err
}

// dates is dateResult of the memory engine: the earliest start and the latest end, the first row in stored order
// on a tie.
func (r sqlRun) dates(ctx context.Context, q db.Querier, calc sqlCalc) (CalculationResult, error) {
	earliest, err := r.extreme(ctx, q, calc.start, "")
	if err != nil {
		return CalculationResult{}, err
	}
	latest, err := r.extreme(ctx, q, calc.end, " DESC")
	if err != nil || earliest == nil || latest == nil {
		return CalculationResult{}, err
	}
	b := db.NewSqlBuilder("SELECT CAST(COUNT(*) AS BIGINT) ")
	r.filtered(b)
	b.Push(" AND ")
	calc.start.stored.render(b)
	b.Push(" IS NOT NULL AND " + calc.start.day + " = 0")
	times, err := r.count(ctx, q, b)
	if err != nil {
		return CalculationResult{}, err
	}
	return dateOutcome(calc.function, earliest, latest, times == 0), nil
}

// extreme is the point of the filtered rows with the smallest (or with " DESC", the largest) local ms.
func (r sqlRun) extreme(ctx context.Context, q db.Querier, date dateExpr, direction string) (*timedPoint, error) {
	b := db.NewSqlBuilder("SELECT ")
	date.ms.render(b)
	b.Push(" AS ms, ")
	date.stored.render(b)
	b.Push(" AS stored, CAST(" + date.day + " AS BIGINT) AS day ")
	r.filtered(b)
	b.Push(" AND ")
	date.stored.render(b)
	b.Push(" IS NOT NULL ORDER BY ms" + direction + ", pages.position, pages.id LIMIT 1")
	var ms, stored, day int64
	err := q.QueryRowContext(ctx, b.SQL(), b.Args()...).Scan(&ms, &stored, &day)
	if err == sql.ErrNoRows {
		return nil, nil
	}
	if err != nil {
		return nil, err
	}
	at := point{at: time.UnixMilli(stored).UTC()}
	if day == 1 {
		at = point{isDay: true, at: civilDay(at.at)}
	}
	return &timedPoint{millis: ms, at: at}, nil
}

// bounds is the local days of the first start and of the last end of the bars of the rows that pass the view's
// filter and the search; false when no row has a bar.
func (r sqlRun) bounds(ctx context.Context, q db.Querier, location *time.Location) (daySpan, bool, error) {
	b := db.NewSqlBuilder("SELECT MIN(q.s), MAX(q.s), MAX(q.e) FROM (SELECT ")
	r.plan.bounds[0].render(b)
	b.Push(" AS s, ")
	r.plan.bounds[1].render(b)
	b.Push(" AS e ")
	r.from(b, len(r.plan.joins), nil, r.plan.base)
	b.Push(") q WHERE q.s IS NOT NULL")
	var low, high, last sql.NullInt64
	if err := q.QueryRowContext(ctx, b.SQL(), b.Args()...).Scan(&low, &high, &last); err != nil {
		return daySpan{}, false, err
	}
	if !low.Valid || !high.Valid {
		return daySpan{}, false, nil
	}
	end := high.Int64
	if last.Valid {
		end = max(end, last.Int64)
	}
	day := func(ms int64) time.Time { return civilDay(time.UnixMilli(ms).In(location)) }
	return daySpan{start: day(low.Int64), end: day(end)}, true, nil
}
