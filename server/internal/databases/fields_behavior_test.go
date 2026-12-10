package databases

import (
	"context"
	"database/sql"
	"fmt"
	"sort"
	"strings"
	"sync"
	"testing"

	"github.com/coollabsio/orbit/server/internal/platform/db"
	"github.com/coollabsio/orbit/server/internal/platform/id"
	"github.com/coollabsio/orbit/server/internal/platform/timestamp"
	"github.com/coollabsio/orbit/server/internal/testdb"
)

// Files, email, phone and unique ID properties, on the store.

// msDatabase is a new database page with the starter schema (POST /pages with kind database).
func msDatabase(t *testing.T, f *fixture, title string) id.ID {
	t.Helper()
	database, _, _, _ := f.databasePage(t, title)
	return database
}

// msAddErr creates a property on database; config is JSON text ("" for none).
func msAddErr(f *fixture, database id.ID, name string, propertyType PropertyType, config string) (DatabaseProperty,
	error) {
	input := NewProperty{Name: &name, Type: propertyType}
	if config != "" {
		input.Config = []byte(config)
	}
	return f.store.CreateProperty(context.Background(), f.workspace, database, f.owner, input, "req", timestamp.Now())
}

func msAdd(t *testing.T, f *fixture, database id.ID, name string, propertyType PropertyType, config string) id.ID {
	t.Helper()
	property, err := msAddErr(f, database, name, propertyType, config)
	if err != nil {
		t.Fatalf("%s: %v", name, err)
	}
	return property.ID
}

// msRaw is values as a request body sends them: JSON-decoded the way the routes decode them, in property id order.
func msRaw(t *testing.T, values map[string]any) []RawValue {
	t.Helper()
	keys := make([]string, 0, len(values))
	for key := range values {
		keys = append(keys, key)
	}
	sort.Strings(keys)
	out := make([]RawValue, 0, len(keys))
	for _, key := range keys {
		propertyID, err := id.Parse(key)
		if err != nil {
			t.Fatal(err)
		}
		out = append(out, RawValue{PropertyID: propertyID, Value: decodeJSON(t, encodeJSON(t, values[key]))})
	}
	return out
}

func msRow(t *testing.T, f *fixture, database id.ID, title string, values map[string]any) id.ID {
	t.Helper()
	row, err := f.store.CreateRow(context.Background(), f.workspace, database, f.owner,
		NewRow{Title: title, Values: msRaw(t, values)}, "req", timestamp.Now())
	if err != nil {
		t.Fatalf("%s: %v", title, err)
	}
	return row.ID
}

func msSet(t *testing.T, f *fixture, database, row id.ID, values map[string]any) error {
	t.Helper()
	_, err := f.store.UpdateValues(context.Background(), f.workspace, database, row, f.owner, msRaw(t, values), "req",
		timestamp.Now())
	return err
}

// msDetail is the database as GET …/databases/{id} returns it, as decoded JSON.
func msDetail(t *testing.T, f *fixture, database id.ID) map[string]any {
	t.Helper()
	detail, err := getWithRows(context.Background(), f.store, f.workspace, database, f.owner, nil)
	if err != nil {
		t.Fatal(err)
	}
	return decodeJSON(t, encodeJSON(t, detail)).(map[string]any)
}

func msItems(value any) []any {
	items, _ := value.([]any)
	return items
}

// msRowOf is the row (or template) with this id in a decoded detail.
func msRowOf(t *testing.T, detail map[string]any, row id.ID) map[string]any {
	t.Helper()
	for _, item := range msItems(detail["rows"]) {
		if item.(map[string]any)["id"] == row.String() {
			return item.(map[string]any)
		}
	}
	t.Fatalf("%s is not a row", row)
	return nil
}

func msValue(t *testing.T, detail map[string]any, row, property id.ID) any {
	t.Helper()
	return msRowOf(t, detail, row)["values"].(map[string]any)[property.String()]
}

func msPropertyNamed(t *testing.T, detail map[string]any, name string) map[string]any {
	t.Helper()
	for _, item := range msItems(detail["properties"]) {
		if item.(map[string]any)["name"] == name {
			return item.(map[string]any)
		}
	}
	t.Fatalf("no property %s", name)
	return nil
}

// msSame fails unless got and want encode to the same JSON (map keys sorted, json.Number as written).
func msSame(t *testing.T, got, want any, context ...any) {
	t.Helper()
	g, w := encodeJSON(t, decodeJSON(t, encodeJSON(t, got))), encodeJSON(t, decodeJSON(t, encodeJSON(t, want)))
	if g != w {
		t.Fatalf("%v\n got %s\nwant %s", fmt.Sprint(context...), g, w)
	}
}

func msWantField(t *testing.T, err error, field string, context ...any) {
	t.Helper()
	if got := invalidField(err); got != field {
		t.Fatalf("%v: error %v, want invalid %s", fmt.Sprint(context...), err, field)
	}
}

func TestEmailAndPhoneValuesMustLookLikeAnAddressAndANumber(t *testing.T) {
	testdb.EachBackend(t, func(t *testing.T, database *db.Database) {
		f := newFixture(t, database)
		contacts := msDatabase(t, f, "Contacts")
		email := msAdd(t, f, contacts, "Email", TypeEmail, "{}")
		phone := msAdd(t, f, contacts, "Phone", TypePhone, "{}")
		row := msRow(t, f, contacts, "Ada", nil)

		longestEmail := strings.Repeat("a", 315) + "@x.io"
		longestPhone := strings.Repeat("1", 50)
		for _, good := range []struct {
			property id.ID
			value    string
		}{{email, "ada@orbit.dev"}, {email, longestEmail}, {phone, "+36 (1) 234-5678.9"}, {phone, longestPhone}} {
			if err := msSet(t, f, contacts, row, map[string]any{good.property.String(): good.value}); err != nil {
				t.Fatalf("%s: %v", good.value, err)
			}
			msSame(t, msValue(t, msDetail(t, f, contacts), row, good.property), good.value)
		}

		for _, bad := range []struct {
			property id.ID
			value    any
		}{
			{email, "no-at-sign"}, {email, "two@at@signs"}, {email, "with space@orbit.dev"}, {email, "@orbit.dev"},
			{email, "ada@"}, {email, strings.Repeat("a", 316) + "@x.io"}, {email, 3},
			{phone, "call me"}, {phone, "+-()"}, {phone, "123a"}, {phone, strings.Repeat("1", 51)},
			{phone, []any{"+36 1"}},
		} {
			err := msSet(t, f, contacts, row, map[string]any{bad.property.String(): bad.value})
			msWantField(t, err, "values."+bad.property.String(), bad.value)
		}
		detail := msDetail(t, f, contacts)
		msSame(t, []any{msValue(t, detail, row, email), msValue(t, detail, row, phone)},
			[]any{longestEmail, longestPhone}, "refused writes change nothing")

		if err := msSet(t, f, contacts, row, map[string]any{email.String(): "", phone.String(): nil}); err != nil {
			t.Fatal(err)
		}
		detail = msDetail(t, f, contacts)
		msSame(t, []any{msValue(t, detail, row, email), msValue(t, detail, row, phone)}, []any{nil, nil})
	})
}

// msNumbers is the unique ID of every row, by title.
func msNumbers(t *testing.T, detail map[string]any, property id.ID) map[string]any {
	t.Helper()
	out := map[string]any{}
	for _, item := range msItems(detail["rows"]) {
		row := item.(map[string]any)
		out[row["title"].(string)] = row["values"].(map[string]any)[property.String()]
	}
	return out
}

func TestUniqueIdsNumberOldAndNewRowsOnEveryCreatePathAndAreNeverReused(t *testing.T) {
	testdb.EachBackend(t, func(t *testing.T, database *db.Database) {
		ctx := context.Background()
		f := newFixture(t, database)
		tickets := msDatabase(t, f, "Tickets")
		var three id.ID
		for _, title := range []string{"One", "Two", "Three"} {
			three = msRow(t, f, tickets, title, nil)
		}
		ticket := msAdd(t, f, tickets, "Ticket", TypeUniqueID, `{"prefix": "TASK", "next": 50}`)
		detail := msDetail(t, f, tickets)
		msSame(t, msNumbers(t, detail, ticket), map[string]any{"One": 1, "Two": 2, "Three": 3},
			"existing rows in creation order; a client's next is ignored")
		msSame(t, msPropertyNamed(t, detail, "Ticket")["config"], map[string]any{"prefix": "TASK", "next": 4})

		four := msRow(t, f, tickets, "Four", nil)
		if err := f.store.TrashRows(ctx, f.workspace, tickets, f.owner, []id.ID{four}, "req",
			timestamp.Now()); err != nil {
			t.Fatal(err)
		}
		five := msRow(t, f, tickets, "Five", nil)
		f.exec(t, "DELETE FROM pages WHERE id = $1", three) // purge
		six := msRow(t, f, tickets, "Six", nil)

		// A duplicate of Six: the page store copies the row and its values, then renumbers the copy.
		duplicate := id.New()
		now := timestamp.Now()
		f.exec(t, "INSERT INTO pages (id, workspace_id, parent_id, teamspace_id, title, content_json, content_text, "+
			"position, creator_id, updated_by, version, created_at, updated_at) "+
			"VALUES ($1, $2, $3, $4, 'Six (copy)', '[]', '', 10, $5, $6, 0, $7, $8)",
			duplicate, f.workspace, tickets, f.teamspace, f.owner, f.owner, now, now)
		f.exec(t, "INSERT INTO page_property_values (page_id, property_id, workspace_id, value_json, updated_by, "+
			"updated_at) SELECT $1, property_id, workspace_id, value_json, updated_by, updated_at "+
			"FROM page_property_values WHERE page_id = $2",
			duplicate, six)
		msWrite(t, f, func(tx *sql.Tx) error {
			return RenumberCopy(ctx, tx, f.workspace, tickets, duplicate, f.owner, timestamp.Now())
		})

		template, err := f.store.CreateTemplate(ctx, f.workspace, tickets, f.owner,
			NewTemplate{Name: "Like five", From: &five}, "req", timestamp.Now())
		if err != nil {
			t.Fatal(err)
		}
		templated, err := f.store.CreateRowFromTemplate(ctx, f.workspace, tickets, f.owner,
			NewRow{Title: "Templated"}, template.ID, nil, "req", timestamp.Now())
		if err != nil {
			t.Fatal(err)
		}

		// A page moved in: the page store sets its parent, then carries its values into the database.
		moved := id.New()
		f.exec(t, "INSERT INTO pages (id, workspace_id, parent_id, teamspace_id, title, content_json, content_text, "+
			"position, creator_id, updated_by, version, created_at, updated_at) "+
			"VALUES ($1, $2, NULL, $3, 'Moved in', '[]', '', 5, $4, $5, 0, $6, $7)",
			moved, f.workspace, f.teamspace, f.owner, f.owner, now, now)
		msMovePage(t, f, moved, nil, &tickets)
		// Restore Four.
		f.exec(t, "UPDATE pages SET deleted_at = NULL, trashed_with = NULL WHERE id = $1", four)

		detail = msDetail(t, f, tickets)
		msSame(t, msNumbers(t, detail, ticket), map[string]any{"One": 1, "Two": 2, "Four": 4, "Five": 5, "Six": 6,
			"Six (copy)": 7, "Templated": 8, "Moved in": 9}, "a restored row keeps its number; 3 is never given again")
		msSame(t, msValue(t, detail, templated.ID, ticket), 8)
		templates := msItems(detail["templates"])
		if _, ok := templates[0].(map[string]any)["values"].(map[string]any)[ticket.String()]; ok {
			t.Fatalf("a template has no number: %v", templates[0])
		}
		msSame(t, msPropertyNamed(t, detail, "Ticket")["config"], map[string]any{"prefix": "TASK", "next": 10})

		msWantField(t, msSet(t, f, tickets, five, map[string]any{ticket.String(): 99}), "values."+ticket.String(),
			"clients never write numbers")
		_, err = msAddErr(f, tickets, "Again", TypeUniqueID, "")
		msWantField(t, err, "type", "one per database")
		for _, prefix := range []string{"ELEVEN_CHAR", "A-B", "ÁB"} {
			other := msDatabase(t, f, "Other")
			_, err := msAddErr(f, other, "ID", TypeUniqueID, encodeJSON(t, map[string]any{"prefix": prefix}))
			msWantField(t, err, "config.prefix", prefix)
		}
	})
}

func TestConcurrentRowCreatesGetDistinctNumbers(t *testing.T) {
	testdb.EachBackend(t, func(t *testing.T, database *db.Database) {
		f := newFixture(t, database)
		rush := msDatabase(t, f, "Rush")
		ticket := msAdd(t, f, rush, "Ticket", TypeUniqueID, "{}")
		var wait sync.WaitGroup
		errs := make([]error, 12)
		for n := range 12 {
			wait.Add(1)
			go func() {
				defer wait.Done()
				_, errs[n] = f.store.CreateRow(context.Background(), f.workspace, rush, f.owner,
					NewRow{Title: fmt.Sprintf("Row %d", n)}, "req", timestamp.Now())
			}()
		}
		wait.Wait()
		for _, err := range errs {
			if err != nil {
				t.Fatal(err)
			}
		}
		msWantNumbers(t, msNumbers(t, msDetail(t, f, rush), ticket), 12)
	})
}

// msWantNumbers fails unless the numbers are 1 to count, each once.
func msWantNumbers(t *testing.T, numbers map[string]any, count int) {
	t.Helper()
	seen := map[string]bool{}
	for _, number := range numbers {
		seen[fmt.Sprint(number)] = true
	}
	for n := 1; n <= count; n++ {
		if !seen[fmt.Sprint(n)] {
			t.Fatalf("numbers %v, want 1 to %d", numbers, count)
		}
	}
	if len(seen) != count || len(numbers) != count {
		t.Fatalf("numbers %v, want 1 to %d", numbers, count)
	}
}

// Two servers of one database: db.Open refuses a second owner of a test database (exclusive ownership), so the
// second server is a second Store on the same pool. On Postgres each transaction still runs on its own pooled
// connection and takes the shared advisory lock, as on two servers.
func TestTwoServersOfOneDatabaseNeverGiveANumberTwice(t *testing.T) {
	testdb.EachBackend(t, func(t *testing.T, database *db.Database) {
		f := newFixture(t, database)
		shared := msDatabase(t, f, "Shared")
		ticket := msAdd(t, f, shared, "Ticket", TypeUniqueID, "")
		stores := []*Store{f.store, NewStore(database)}
		var wait sync.WaitGroup
		created := make([]DatabaseRow, 16)
		errs := make([]error, 16)
		for n := range 16 {
			wait.Add(1)
			go func() {
				defer wait.Done()
				created[n], errs[n] = stores[n%2].CreateRow(context.Background(), f.workspace, shared, f.owner,
					NewRow{Title: fmt.Sprintf("Row %d", n)}, "req", timestamp.Now())
			}()
		}
		wait.Wait()
		numbers := map[string]any{}
		for n, row := range created {
			if errs[n] != nil {
				t.Fatal(errs[n])
			}
			numbers[row.Title] = row.Values[ticket.String()]
		}
		msWantNumbers(t, numbers, 16) // each create returns its own number
	})
}

// msUpload stores a file of page as the page file route does: a blob and a page_files row.
func msUpload(t *testing.T, f *fixture, page id.ID, name string) id.ID {
	t.Helper()
	blob, file := id.New(), id.New()
	now := timestamp.Now()
	f.exec(t, "INSERT INTO attachment_blobs (id, workspace_id, sha256, byte_size, storage_key, created_at, "+
		"quarantine_until) VALUES ($1, $2, $3, 4, $4, $5, 0)", blob, f.workspace, blob.String(), "blobs/"+blob.String(),
		now)
	f.exec(t, "INSERT INTO page_files (id, workspace_id, page_id, blob_id, file_name, mime_type, size_bytes, "+
		"uploaded_by, created_at) VALUES ($1, $2, $3, $4, $5, 'image/png', 4, $6, $7)",
		file, f.workspace, page, blob, name, f.owner, now)
	return file
}

func TestAFilesValueNamesFilesOfItsOwnRow(t *testing.T) {
	testdb.EachBackend(t, func(t *testing.T, database *db.Database) {
		f := newFixture(t, database)
		assets := msDatabase(t, f, "Assets")
		files := msAdd(t, f, assets, "Files", TypeFiles, "{}")
		row := msRow(t, f, assets, "Logo", nil)
		other := msRow(t, f, assets, "Other", nil)
		logo := msUpload(t, f, row, "logo.png")
		spare := msUpload(t, f, row, "spare.png")
		foreign := msUpload(t, f, other, "foreign.png")
		key := files.String()

		if err := msSet(t, f, assets, row, map[string]any{key: []any{
			map[string]any{"file_id": spare.String(), "name": "renamed.exe"},
			map[string]any{"file_id": logo.String(), "name": "x"},
		}}); err != nil {
			t.Fatal(err)
		}
		msSame(t, msValue(t, msDetail(t, f, assets), row, files), []any{
			map[string]any{"file_id": spare.String(), "name": "spare.png"},
			map[string]any{"file_id": logo.String(), "name": "logo.png"},
		}, "names come from the stored files, in the order sent")

		tooMany := make([]any, 21)
		for i := range tooMany {
			tooMany[i] = map[string]any{"file_id": id.New().String(), "name": "f"}
		}
		for _, bad := range []any{
			[]any{map[string]any{"file_id": foreign.String(), "name": "foreign.png"}},
			[]any{map[string]any{"file_id": id.New().String(), "name": "gone.png"}},
			[]any{map[string]any{"file_id": logo.String(), "name": "a"}, map[string]any{"file_id": logo.String(), "name": "b"}},
			[]any{map[string]any{"file_id": logo.String(), "name": ""}},
			tooMany,
			"logo.png",
		} {
			msWantField(t, msSet(t, f, assets, row, map[string]any{key: bad}), "values."+key, bad)
		}

		// A file taken out of the value stays a file of the row.
		if err := msSet(t, f, assets, row, map[string]any{key: []any{
			map[string]any{"file_id": logo.String(), "name": "logo.png"}}}); err != nil {
			t.Fatal(err)
		}
		var kept int64
		if err := database.Pool().QueryRowContext(context.Background(),
			"SELECT CAST(COUNT(*) AS BIGINT) FROM page_files WHERE id = $1 AND page_id = $2", spare, row).
			Scan(&kept); err != nil || kept != 1 {
			t.Fatalf("spare file: %d %v", kept, err)
		}
		msSame(t, msValue(t, msDetail(t, f, assets), row, files),
			[]any{map[string]any{"file_id": logo.String(), "name": "logo.png"}})
	})
}
