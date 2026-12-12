package databases

// Which formula and rollup values are stored (spec 5.2, 9.19), and what a stored value depends on besides the data
// of its rows. storageOf is the one rule: the stored values of a property are current while its fingerprint is
// unchanged and no row is marked.
//
//   - A value is stored only when it is the same for every reader at every time: no clock, no time zone, no member
//     names, and related pages that every reader of the database can read.
//   - The fingerprint covers the config every value follows: the property's own config, each property it reads
//     (type and config), the relation and the rolled-up property of a rollup, and computeVersion.
//   - The sources are the relations whose links and linked rows feed the value: a change of a linked row marks
//     the rows that link to it (the triggers of migration 20261209081759_computed_values).

import (
	"crypto/sha256"
	"encoding/hex"
	"slices"

	"github.com/coollabsio/orbit/server/internal/platform/id"
	"github.com/coollabsio/orbit/server/internal/platform/jsonx"
)

// computeVersion is the version of the computation itself: a release that changes what a formula or rollup
// returns bumps it, so every stored value is computed again.
const computeVersion = 1

// storedForm is how the memory engine reads a computed value (classOf and cellOf), and so which plain kind the
// SQL engine reads its stored value as.
type storedForm uint8

const (
	formNumber storedForm = iota
	formCheckbox
	// formText: a text; a formula list reads as its items' text.
	formText
	formDate
	// formTextList: a rollup's show_original or show_unique: filters and sorts read the items joined with ", ",
	// count_values and count_unique count the items.
	formTextList
)

// formOf is the storedForm of a formula or rollup by its result; false for another kind, or a result that reads
// as people or pages.
func formOf(kind PropertyKind) (storedForm, bool) {
	switch kind.Type {
	case TypeFormula:
		result := kind.Formula.ResultType
		switch {
		case result.Base == FormulaPerson || result.Base == FormulaPage:
			return 0, false
		case result.Lists > 0:
			return formText, true
		}
		switch result.Base {
		case FormulaNumber:
			return formNumber, true
		case FormulaBoolean:
			return formCheckbox, true
		case FormulaDate:
			return formDate, true
		}
		return formText, true
	case TypeRollup:
		switch rollupResult(kind.Rollup.Function) {
		case rollupList:
			return formTextList, true
		case rollupDate:
			return formDate, true
		}
		return formNumber, true
	}
	return 0, false
}

// computedTarget is a database that a relation of the database links to.
type computedTarget struct {
	properties []Property
	// Every reader can read every row: a teamspace database. A relation cell lists the linked pages its reader
	// can read (a teamspace page, or the reader's own private page), so only then is a value the same for all.
	open bool
}

// computedSource is the page_relations rows of a relation as one property sees them: side is the column that
// holds the property's own row (0: page_id, a primary relation; 1: related_page_id, the synced side).
type computedSource struct {
	relationKey id.ID
	side        int64
}

// storage is how the values of a stored property are kept.
type storage struct {
	fingerprint string
	// Sorted, without duplicates.
	sources []computedSource
	form    storedForm
}

// storageOf is the storage of property (a property of the database whose properties are properties), or why its
// values are not stored. targets holds every database the relations of properties link to.
func storageOf(property Property, properties []Property, targets map[id.ID]computedTarget) (storage, string) {
	switch property.Kind.Type {
	case TypeFormula:
		return formulaStorage(property, properties, targets)
	case TypeRollup:
		return rollupStorage(property, properties, targets)
	}
	return storage{}, "not a formula or rollup"
}

// describe is what a value reads of a property: its id, type and config. Not its name: prop("…") holds ids.
func describe(property Property) []any {
	return []any{property.ID.String(), string(property.Kind.Type), property.Kind.ConfigText()}
}

func fingerprintOf(input any) string {
	text, _ := jsonx.Marshal([]any{computeVersion, input})
	digest := sha256.Sum256(text)
	return hex.EncodeToString(digest[:])
}

// relationSource is the relation relationID of properties as a source; a reason when it is no relation, its
// target is gone, or some reader cannot read every row it can link to.
func relationSource(relationID id.ID, properties []Property, targets map[id.ID]computedTarget) (*Property,
	computedSource, computedTarget, string) {
	relation := findProperty(properties, relationID)
	if relation == nil || relation.Kind.Type != TypeRelation {
		return nil, computedSource{}, computedTarget{}, "the relation is gone"
	}
	config := relation.Kind.Relation
	target, ok := targets[config.DatabaseID]
	if !ok {
		return nil, computedSource{}, computedTarget{}, "the related database is gone"
	}
	if !target.open {
		return nil, computedSource{}, computedTarget{}, "related pages that some readers cannot read"
	}
	side, ok := config.side(relation.ID)
	if !ok {
		return nil, computedSource{}, computedTarget{}, "the relation is gone"
	}
	source := computedSource{relationKey: side.key}
	if !config.Primary {
		source.side = 1
	}
	return relation, source, target, ""
}

func rollupStorage(property Property, properties []Property, targets map[id.ID]computedTarget) (storage, string) {
	config := property.Kind.Rollup
	relation, source, target, reason := relationSource(config.RelationPropertyID, properties, targets)
	if reason != "" {
		return storage{}, reason
	}
	rolled := findProperty(target.properties, config.TargetPropertyID)
	if rolled == nil {
		return storage{}, "the rolled-up property is gone"
	}
	switch rolled.Kind.Type {
	case TypePerson, TypeCreatedBy, TypeLastEditedBy:
		return storage{}, "rolls up member names, which can change"
	case TypeRelation:
		return storage{}, "rolls up the titles of pages one level further"
	case TypeRollup, TypeFormula:
		return storage{}, "rolls up a computed value"
	case TypeLastEditedTime:
		// Every edit of a related page would mark the rows that link to it.
		return storage{}, "rolls up the last edited time, which every edit changes"
	}
	form, _ := formOf(property.Kind)
	return storage{
		fingerprint: fingerprintOf(map[string]any{"rollup": describe(property), "relation": describe(*relation),
			"target": describe(*rolled)}),
		sources: []computedSource{source},
		form:    form,
	}, ""
}

func formulaStorage(property Property, properties []Property, targets map[id.ID]computedTarget) (storage, string) {
	form, ok := formOf(property.Kind)
	switch {
	case !ok:
		return storage{}, "a person or page result"
	case form == formDate:
		return storage{}, "a date result depends on the time zone"
	}
	index := slices.IndexFunc(properties, func(candidate Property) bool { return candidate.ID == property.ID })
	if index < 0 {
		return storage{}, "the formula is gone"
	}
	reads := formulaReadsOf(properties, index)
	if reads.dates {
		return storage{}, "calls now(), today() or a date function"
	}
	// Whether the formula at at is within MaxFormulas: past it, its value is an error.
	ranked := func(at int) bool {
		count := 0
		for _, other := range properties[:at] {
			if other.Kind.Type == TypeFormula {
				count++
			}
		}
		return count < MaxFormulas
	}
	var sources []computedSource
	var inputs []any
	for _, at := range append(reads.properties, index) {
		read := properties[at]
		switch read.Kind.Type {
		case TypePerson, TypeCreatedBy, TypeLastEditedBy:
			return storage{}, "reads people, whose names can change"
		case TypeDate, TypeCreatedTime, TypeLastEditedTime:
			return storage{}, "reads a date, which depends on the time zone"
		case TypeRelation:
			_, source, _, reason := relationSource(read.ID, properties, targets)
			if reason != "" {
				return storage{}, reason
			}
			sources = append(sources, source)
		case TypeRollup:
			rollup, reason := rollupStorage(read, properties, targets)
			if reason != "" {
				return storage{}, reason
			}
			if rollup.form == formDate {
				return storage{}, "reads a date, which depends on the time zone"
			}
			sources = append(sources, rollup.sources...)
			inputs = append(inputs, rollup.fingerprint)
		case TypeFormula:
			inputs = append(inputs, ranked(at))
		}
		inputs = append(inputs, describe(read))
	}
	// An error names properties and depends on the order of the formulas: any change of the database's
	// properties can change it.
	schema := []any{}
	if reads.failed {
		for _, other := range properties {
			schema = append(schema, []any{describe(other), other.Name, other.Position})
		}
	}
	slices.SortFunc(sources, func(a, b computedSource) int {
		if c := slices.Compare(a.relationKey[:], b.relationKey[:]); c != 0 {
			return c
		}
		return int(a.side - b.side)
	})
	return storage{
		fingerprint: fingerprintOf(map[string]any{"formula": inputs, "schema": schema}),
		sources:     slices.Compact(sources),
		form:        form,
	}, ""
}

// formulaReads is what the value of one formula reads, through the formulas it reads.
type formulaReads struct {
	// The indexes of every property the formula reads, the formulas it reads included, ascending.
	properties []int
	// It calls now(), today() or a date function. Only date values and these read the clock or the time zone.
	dates bool
	// The formula, or a formula it reads, does not compile: its value is an error whose text can follow any
	// property of the database.
	failed bool
}

// formulaReadsOf is the formulaReads of the formula at index of properties.
func formulaReadsOf(properties []Property, index int) formulaReads {
	programs := map[int]compiledFormula{}
	for _, compiled := range compileAll(properties) {
		programs[compiled.index] = compiled
	}
	var reads formulaReads
	seen := make([]bool, len(properties))
	seen[index] = true
	pending := []int{index}
	for len(pending) > 0 {
		at := pending[len(pending)-1]
		pending = pending[:len(pending)-1]
		program, ok := programs[at]
		if !ok {
			continue
		}
		if program.err != nil {
			reads.failed = true
			continue
		}
		if program.ir == nil {
			continue
		}
		used := make([]bool, len(properties))
		markUsed(program.ir, used)
		reads.dates = reads.dates || callsDates(program.ir)
		for read, isUsed := range used {
			if isUsed && !seen[read] {
				seen[read] = true
				reads.properties = append(reads.properties, read)
				pending = append(pending, read)
			}
		}
	}
	slices.Sort(reads.properties)
	return reads
}

// datedFunctions read the clock, or make or read a date.
var datedFunctions = map[string]bool{"now": true, "today": true, "dateAdd": true, "dateSubtract": true,
	"dateBetween": true, "dateStart": true, "dateEnd": true, "dateRange": true, "formatDate": true,
	"parseDate": true, "year": true, "month": true, "date": true, "day": true, "hour": true, "minute": true,
	"week": true, "timestamp": true, "fromTimestamp": true}

func callsDates(ir *fir) bool {
	if (ir.kind == irCall || ir.kind == irLambda) && datedFunctions[ir.fn] {
		return true
	}
	if ir.kind == irConst && ir.val.kind == valDate {
		return true
	}
	for _, item := range ir.items {
		if callsDates(item) {
			return true
		}
	}
	for _, step := range ir.rest {
		if callsDates(step.ir) {
			return true
		}
	}
	return false
}
