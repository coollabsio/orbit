package databases

import (
	"strings"
	"testing"

	"github.com/coollabsio/orbit/server/internal/platform/db"
	"github.com/coollabsio/orbit/server/internal/platform/id"
	"github.com/coollabsio/orbit/server/internal/platform/timestamp"
	"github.com/coollabsio/orbit/server/internal/testdb"
)

// The form cases, on the store.

// tbForm is the fixture's database with a form "Intake" asking for the title (required), a Score number and a
// Stage select (required, one option s1).
type tbForm struct {
	*fixture
	view                id.ID
	title, score, stage string
}

func tbNewForm(t *testing.T, database *db.Database) *tbForm {
	t.Helper()
	f := &tbForm{fixture: newFixture(t, database)}
	f.title = f.fixture.title.String()
	f.score = tbProp(t, f.fixture, f.database, "Score", TypeNumber, "").String()
	f.stage = tbProp(t, f.fixture, f.database, "Stage", TypeSelect,
		`{"options": [{"id": "s1", "name": "New", "color": "blue"}]}`).String()
	f.view = tbView(t, f.fixture, f.database, "Intake", ViewForm, `{"form": {"questions": [
		{"property_id": "`+f.title+`", "required": true, "label": "What happened?"},
		{"property_id": "`+f.score+`"},
		{"property_id": "`+f.stage+`", "required": true}]}}`).ID
	return f
}

// submit sends answers (a JSON object by property id) as actor.
func (f *tbForm) submit(t *testing.T, actor, db, view id.ID, answers string) (DatabaseRow, error) {
	t.Helper()
	submission := FormSubmission{ViewID: view}
	for _, value := range tbValues(t, answers) {
		submission.Answers = append(submission.Answers, FormAnswer{PropertyID: value.PropertyID, Value: value.Value})
	}
	return f.store.SubmitForm(tbCtx, f.workspace, db, actor, submission, "req", timestamp.Now())
}

func (f *tbForm) jam() string { return `{"` + f.title + `": "Jam", "` + f.stage + `": "s1"}` }

func tbQuestions(t *testing.T, view DatabaseView) string {
	t.Helper()
	var out []string
	for _, question := range view.Config.Form.Questions {
		mark := ""
		if question.Required {
			mark = "!"
		}
		out = append(out, question.PropertyID.String()+mark)
	}
	return strings.Join(out, ",")
}

func TestAMemberWhoCanReadSubmitsARowTheyCreated(t *testing.T) {
	testdb.EachBackend(t, func(t *testing.T, database *db.Database) {
		f := tbNewForm(t, database)
		row, err := f.submit(t, f.member, f.database, f.view,
			`{"`+f.title+`": "  Printer jam  ", "`+f.score+`": 3, "`+f.stage+`": "s1"}`)
		if err != nil {
			t.Fatal(err)
		}
		if row.Title != "Printer jam" || row.CreatedBy != f.member {
			t.Fatalf("row %+v", row)
		}
		tbSame(t, "values", row.Values, `{"`+f.score+`": 3.0, "`+f.stage+`": "s1"}`)
		detail := tbGet(t, f.fixture, f.database)
		if detail.Rows[0].ID != row.ID || detail.Rows[0].CreatedBy != f.member {
			t.Fatalf("rows %+v", detail.Rows)
		}
		if count := tbCount(t, f.fixture, "SELECT CAST(COUNT(*) AS BIGINT) FROM audit_events WHERE action = "+
			"'database.form_submitted' AND actor_id = $1", f.member); count != 1 {
			t.Fatalf("audit events %d", count)
		}

		// A private database's form is not found for other members.
		private, _, _, _ := f.databasePage(t, "Diary")
		tbPrivate(t, f.fixture, private)
		view := tbView(t, f.fixture, private, "Form", ViewForm, "").ID
		_, err = f.submit(t, f.member, private, view, `{}`)
		tbWantErr(t, err, ErrNotFound)
	})
}

func TestAnswersAreCheckedAgainstTheQuestions(t *testing.T) {
	testdb.EachBackend(t, func(t *testing.T, database *db.Database) {
		f := tbNewForm(t, database)
		other := tbProp(t, f.fixture, f.database, "Other", TypeText, "").String()
		title, score, stage := f.title, f.score, f.stage
		for _, c := range []struct{ answers, field string }{
			{`{"` + stage + `": "s1"}`, title},
			{`{"` + title + `": "   ", "` + stage + `": "s1"}`, title},
			{`{"` + title + `": "Jam"}`, stage},
			{`{"` + title + `": "Jam", "` + stage + `": "nope"}`, stage},
			{`{"` + title + `": "Jam", "` + stage + `": "s1", "` + score + `": "three"}`, score},
			{`{"` + title + `": "Jam", "` + stage + `": "s1", "` + other + `": "not asked"}`, other},
			{`{"` + title + `": 7, "` + stage + `": "s1"}`, title},
			{`{"` + title + `": "` + strings.Repeat("x", 501) + `", "` + stage + `": "s1"}`, title},
		} {
			_, err := f.submit(t, f.owner, f.database, f.view, c.answers)
			tbWantField(t, err, "answers."+c.field)
		}
		// An answer key that is no property id is refused where the body is read.
		status, body := f.http(t, f.owner).call("POST", "databases/"+f.database.String()+"/forms/"+f.view.String()+
			"/submit", `{"answers": {"not-an-id": 1}}`)
		if status != 422 || body.(map[string]any)["detail"] != "answers.not-an-id" {
			t.Fatalf("not-an-id: %d %v", status, body)
		}
		if rows := len(tbGet(t, f.fixture, f.database).Rows); rows != 0 {
			t.Fatalf("rows %d", rows)
		}
		// An optional question may stay empty.
		row, err := f.submit(t, f.owner, f.database, f.view,
			`{"`+title+`": "Jam", "`+stage+`": "s1", "`+score+`": null}`)
		if err != nil {
			t.Fatal(err)
		}
		tbSame(t, "values", row.Values, `{"`+stage+`": "s1"}`)
	})
}

func TestAClosedFormOrAnotherViewTakesNoAnswers(t *testing.T) {
	testdb.EachBackend(t, func(t *testing.T, database *db.Database) {
		f := tbNewForm(t, database)
		view := tbGet(t, f.fixture, f.database).Views[1]
		config := view.Config
		form := *config.Form
		form.Access = FormClosed
		config.Form = &form
		if _, err := f.store.UpdateView(tbCtx, f.workspace, f.database, f.view, f.owner, ViewChanges{Config: &config},
			"req", timestamp.Now()); err != nil {
			t.Fatal(err)
		}
		_, err := f.submit(t, f.owner, f.database, f.view, f.jam())
		tbWantErr(t, err, ErrFormClosed)

		_, err = f.submit(t, f.owner, f.database, f.fixture.view, f.jam())
		tbWantErr(t, err, ErrViewNotFound)
		if rows := len(tbGet(t, f.fixture, f.database).Rows); rows != 0 {
			t.Fatalf("rows %d", rows)
		}
	})
}

func TestAMemberSubmitsAtMost30FormsAnHour(t *testing.T) {
	testdb.EachBackend(t, func(t *testing.T, database *db.Database) {
		f := tbNewForm(t, database)
		for at := range 30 {
			if _, err := f.submit(t, f.member, f.database, f.view, f.jam()); err != nil {
				t.Fatalf("submission %d: %v", at, err)
			}
		}
		_, err := f.submit(t, f.member, f.database, f.view, f.jam())
		tbWantErr(t, err, ErrFormRateLimit)
		// The limit is per member, and submissions older than an hour no longer count.
		if _, err := f.submit(t, f.owner, f.database, f.view, f.jam()); err != nil {
			t.Fatal(err)
		}
		f.exec(t, "UPDATE audit_events SET occurred_at = occurred_at - 3600001 WHERE action = 'database.form_submitted'")
		if _, err := f.submit(t, f.member, f.database, f.view, f.jam()); err != nil {
			t.Fatal(err)
		}
		if rows := len(tbGet(t, f.fixture, f.database).Rows); rows != 32 {
			t.Fatalf("rows %d", rows)
		}
	})
}

func TestASubmissionToAFullDatabaseIsRefused(t *testing.T) {
	testdb.EachBackend(t, func(t *testing.T, database *db.Database) {
		f := tbNewForm(t, database)
		LowerRowCap(f.database, 20)
		tbSeedRows(t, f.fixture, f.database, 20)
		_, err := f.submit(t, f.owner, f.database, f.view, f.jam())
		tbWantErr(t, err, ErrRowLimit)
		if count := tbCount(t, f.fixture, "SELECT CAST(COUNT(*) AS BIGINT) FROM audit_events WHERE action = "+
			"'database.form_submitted' AND workspace_id = $1", f.workspace); count != 0 {
			t.Fatalf("audit events %d", count)
		}
	})
}

func TestFormConfigsAreRepairedAndChecked(t *testing.T) {
	testdb.EachBackend(t, func(t *testing.T, database *db.Database) {
		f := tbNewForm(t, database)
		ff, db := f.fixture, f.database

		// A new form view asks for the title, required.
		fresh := tbView(t, ff, db, "Fresh", ViewForm, "")
		if got := tbQuestions(t, fresh); got != f.title+"!" {
			t.Fatalf("questions %s", got)
		}
		tbSame(t, "access", tbTree(t, fresh.Config).(map[string]any)["form"].(map[string]any)["access"], `"members"`)

		// Computed, generated, files and repeated questions are dropped; others keep their order.
		created := tbProp(t, ff, db, "Created", TypeCreatedTime, "").String()
		files := tbProp(t, ff, db, "Files", TypeFiles, "").String()
		number := tbProp(t, ff, db, "Ticket", TypeUniqueID, "").String()
		formula := tbProp(t, ff, db, "Twice", TypeFormula, `{"expression": "prop(\"Score\") * 2"}`).String()
		saved := tbView(t, ff, db, "Mixed", ViewForm, `{"form": {"questions": [
			{"property_id": "`+f.score+`"}, {"property_id": "`+created+`"}, {"property_id": "`+files+`"},
			{"property_id": "`+number+`"}, {"property_id": "`+formula+`"},
			{"property_id": "`+f.score+`", "required": true}, {"property_id": "`+f.title+`", "required": true}]}}`)
		if got := tbQuestions(t, saved); got != f.score+","+f.title+"!" {
			t.Fatalf("questions %s", got)
		}

		// A deleted property's question goes; a table view keeps no form.
		if err := f.store.DeleteProperty(tbCtx, f.workspace, db, id.MustParse(f.stage), f.owner, "req",
			timestamp.Now()); err != nil {
			t.Fatal(err)
		}
		for _, view := range tbGet(t, ff, db).Views {
			if view.ID == f.view {
				if got := tbQuestions(t, view); got != f.title+"!,"+f.score {
					t.Fatalf("intake questions %s", got)
				}
			}
		}
		table := tbView(t, ff, db, "Table", ViewTable, `{"form": {"questions": [{"property_id": "`+f.title+`"}]}}`)
		if table.Config.Form != nil {
			t.Fatalf("table form %+v", table.Config.Form)
		}

		// Limits name the field.
		for _, c := range []struct{ config, field string }{
			{`{"form": {"questions": [{"property_id": "` + f.title + `", "label": "` + strings.Repeat("x", 201) +
				`"}]}}`, "config.form.questions[0].label"},
			{`{"form": {"questions": [], "description": "` + strings.Repeat("x", 2001) + `"}}`,
				"config.form.description"},
			{`{"form": {"questions": [], "submit_label": "` + strings.Repeat("x", 201) + `"}}`,
				"config.form.submit_label"},
		} {
			_, err := tbViewErr(t, ff, db, "Bad", ViewForm, c.config)
			tbWantField(t, err, c.field)
		}
		// An unknown access fails where the body's config is read.
		status, body := f.http(t, f.owner).call("POST", "databases/"+db.String()+"/views",
			`{"name": "Bad", "type": "form", "config": {"form": {"access": "public"}}}`)
		if status != 422 || body.(map[string]any)["detail"] != "config" {
			t.Fatalf("public access: %d %v", status, body)
		}
	})
}
