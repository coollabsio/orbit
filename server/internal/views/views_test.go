package views

import (
	"context"
	"errors"
	"strings"
	"testing"

	"github.com/coollabsio/orbit/server/internal/platform/db"
	"github.com/coollabsio/orbit/server/internal/platform/id"
	"github.com/coollabsio/orbit/server/internal/platform/timestamp"
	"github.com/coollabsio/orbit/server/internal/taskfilter"
	"github.com/coollabsio/orbit/server/internal/tasks"
	"github.com/coollabsio/orbit/server/internal/testdb"
)

type fixture struct {
	ws, owner, admin, member, other, guest, project, private id.ID
}

func setup(t *testing.T, database *db.Database) fixture {
	t.Helper()
	f := fixture{owner: testdb.User(t, database, "owner@example.com"), admin: testdb.User(t, database, "admin@example.com"),
		member: testdb.User(t, database, "member@example.com"), other: testdb.User(t, database, "other@example.com"),
		guest: testdb.User(t, database, "guest@example.com")}
	f.ws = testdb.Workspace(t, database, f.owner, "Acme")
	testdb.Member(t, database, f.ws, f.admin, "admin")
	testdb.Member(t, database, f.ws, f.member, "member")
	testdb.Member(t, database, f.ws, f.other, "member")
	testdb.Member(t, database, f.ws, f.guest, "guest")
	f.project, f.private = id.New(), id.New()
	now := timestamp.Now()
	for _, p := range []struct {
		id      id.ID
		key     string
		private int64
	}{{f.project, "ENG", 0}, {f.private, "SEC", 1}} {
		if _, err := database.Pool().ExecContext(context.Background(), "INSERT INTO projects (id, workspace_id, name, "+
			"project_key, color, private, created_at, updated_at) VALUES ($1, $2, $3, $3, '#112233', $4, $5, $6)",
			p.id, f.ws, p.key, p.private, now, now); err != nil {
			t.Fatal(err)
		}
	}
	return f
}

func state(t *testing.T, text string) taskfilter.ViewState {
	t.Helper()
	parsed, err := taskfilter.ParseViewState(text)
	if err != nil {
		t.Fatal(err)
	}
	return parsed
}

const defaultState = `{"filter":{"op":"and","children":[{"field":"priority","operator":"is","value":["high","urgent"]}]},` +
	`"display":{"layout":"list","group_by":"status","sub_group_by":"none","order_by":"manual","order_direction":"asc",` +
	`"properties":["id","status"],"show_completed":"all","show_empty_groups":false,"sub_issues":"nested"}}`

func create(t *testing.T, store *Store, f fixture, actor id.ID, name string, visibility Visibility) SavedViewRecord {
	t.Helper()
	view, err := store.CreateView(context.Background(), f.ws, actor, ViewCreate{Name: name, Visibility: visibility,
		State: state(t, defaultState)}, "r")
	if err != nil {
		t.Fatal(err)
	}
	return view
}

func expectErr(t *testing.T, err, want error) {
	t.Helper()
	if !errors.Is(err, want) {
		t.Fatalf("error = %v, want %v", err, want)
	}
}

func expectInvalid(t *testing.T, err error, field string) {
	t.Helper()
	var invalid *tasks.InvalidError
	if !errors.As(err, &invalid) || invalid.Field != field {
		t.Fatalf("error = %v, want Invalid(%s)", err, field)
	}
}

func TestViewVisibilityAndEditRights(t *testing.T) {
	testdb.EachBackend(t, func(t *testing.T, database *db.Database) {
		f := setup(t, database)
		ctx, store := context.Background(), NewStore(database)
		personal := create(t, store, f, f.member, "  Mine  ", Personal)
		if personal.Name != "Mine" || !personal.CanEdit || !personal.CanChangeVisibility || personal.Version != 1 {
			t.Fatalf("created = %+v", personal)
		}
		for _, user := range []id.ID{f.owner, f.other, f.guest} {
			_, err := store.GetView(ctx, f.ws, user, personal.ID)
			expectErr(t, err, tasks.ErrNotFound)
		}
		shared := create(t, store, f, f.member, "Shared", Workspace)
		seen, err := store.GetView(ctx, f.ws, f.other, shared.ID)
		if err != nil || seen.CanEdit || seen.CanChangeVisibility {
			t.Fatalf("other member's read = %+v, %v", seen, err)
		}
		name := "Renamed"
		_, err = store.UpdateView(ctx, f.ws, f.other, shared.ID, ViewUpdate{ExpectedVersion: 1, Name: &name}, "r")
		expectErr(t, err, tasks.ErrForbidden)
		renamed, err := store.UpdateView(ctx, f.ws, f.admin, shared.ID, ViewUpdate{ExpectedVersion: 1, Name: &name}, "r")
		if err != nil || renamed.Name != name || renamed.Version != 2 || renamed.CanChangeVisibility {
			t.Fatalf("admin rename = %+v, %v", renamed, err)
		}
		personalVisibility := Personal
		_, err = store.UpdateView(ctx, f.ws, f.admin, shared.ID, ViewUpdate{ExpectedVersion: 2, Visibility: &personalVisibility}, "r")
		expectErr(t, err, tasks.ErrForbidden)
		_, err = store.UpdateView(ctx, f.ws, f.member, shared.ID, ViewUpdate{ExpectedVersion: 1, Name: &name}, "r")
		var conflict *tasks.VersionConflictError
		if !errors.As(err, &conflict) {
			t.Fatalf("stale update: %v", err)
		}
		// making it personal drops the favorites of everyone but its owner
		for _, user := range []id.ID{f.member, f.other} {
			if err := store.SetFavorite(ctx, f.ws, user, shared.ID, true, "r"); err != nil {
				t.Fatal(err)
			}
		}
		if _, err := store.UpdateView(ctx, f.ws, f.member, shared.ID, ViewUpdate{ExpectedVersion: 2, Visibility: &personalVisibility}, "r"); err != nil {
			t.Fatal(err)
		}
		var favorites int64
		if err := database.Pool().QueryRowContext(ctx, "SELECT COUNT(*) FROM saved_view_favorites WHERE view_id = $1",
			shared.ID).Scan(&favorites); err != nil || favorites != 1 {
			t.Fatalf("favorites = %d, %v", favorites, err)
		}
		list, err := store.ListViews(ctx, f.ws, f.other)
		if err != nil || len(list) != 0 {
			t.Fatalf("other's list = %+v, %v", list, err)
		}
		_, err = store.ListViews(ctx, f.ws, f.guest)
		expectErr(t, err, tasks.ErrNotFound)
		expectErr(t, store.DeleteView(ctx, f.ws, f.other, personal.ID, "r"), tasks.ErrNotFound)
		if err := store.DeleteView(ctx, f.ws, f.member, personal.ID, "r"); err != nil {
			t.Fatal(err)
		}
	})
}

func TestViewFieldsAndStateAreValidated(t *testing.T) {
	testdb.EachBackend(t, func(t *testing.T, database *db.Database) {
		f := setup(t, database)
		ctx, store := context.Background(), NewStore(database)
		long := string(make([]rune, 81))
		bad := "bad icon"
		color := "#ABCDEF"
		for field, input := range map[string]ViewCreate{
			"name":        {Name: "   ", Visibility: Personal},
			"description": {Name: "x", Description: string(make([]rune, 501)), Visibility: Personal},
			"icon":        {Name: "x", Icon: &bad, Visibility: Personal},
		} {
			input.State = state(t, defaultState)
			_, err := store.CreateView(ctx, f.ws, f.owner, input, "r")
			expectInvalid(t, err, field)
		}
		_, err := store.CreateView(ctx, f.ws, f.owner, ViewCreate{Name: long, Visibility: Personal, State: state(t, defaultState)}, "r")
		expectInvalid(t, err, "name")
		view, err := store.CreateView(ctx, f.ws, f.owner, ViewCreate{Name: "x", Color: &color, Visibility: Personal,
			State: state(t, defaultState)}, "r")
		if err != nil || *view.Color != "#abcdef" {
			t.Fatalf("color = %+v, %v", view, err)
		}
		// a state that decodes but does not validate reports the path of its first bad node
		var invalid taskfilter.ViewState
		if err := invalid.UnmarshalJSON([]byte(`{"filter":{"op":"and","children":[{"field":"text","operator":"contains","value":"` + strings.Repeat("x", 201) + `"}]},"display":` + defaultState[strings.Index(defaultState, `"display":`)+10:])); err != nil {
			t.Fatal(err)
		}
		_, err = store.CreateView(ctx, f.ws, f.owner, ViewCreate{Name: "x", Visibility: Personal, State: invalid}, "r")
		var filterError *tasks.InvalidFilterError
		if !errors.As(err, &filterError) || !strings.HasPrefix(filterError.Path, "filter.children[0]") {
			t.Fatalf("invalid state: %v", err)
		}
		// stored state that no longer parses comes back with a state_error
		if _, err := database.Pool().ExecContext(ctx, "UPDATE saved_views SET state_json = 'nope' WHERE id = $1", view.ID); err != nil {
			t.Fatal(err)
		}
		broken, err := store.GetView(ctx, f.ws, f.owner, view.ID)
		if err != nil || broken.State != nil || broken.StateError == nil || *broken.StateError != "is not valid JSON" {
			t.Fatalf("broken = %+v, %v", broken, err)
		}
	})
}

func TestFavoritesAreIdempotentAppendAndReorderAsAPermutation(t *testing.T) {
	testdb.EachBackend(t, func(t *testing.T, database *db.Database) {
		f := setup(t, database)
		ctx, store := context.Background(), NewStore(database)
		a, b, c := create(t, store, f, f.member, "a", Personal), create(t, store, f, f.member, "b", Workspace),
			create(t, store, f, f.member, "c", Personal)
		for _, view := range []SavedViewRecord{c, a, a, b} {
			if err := store.SetFavorite(ctx, f.ws, f.member, view.ID, true, "r"); err != nil {
				t.Fatal(err)
			}
		}
		positions := func() map[id.ID]int64 {
			list, err := store.ListViews(ctx, f.ws, f.member)
			if err != nil {
				t.Fatal(err)
			}
			got := map[id.ID]int64{}
			for _, view := range list {
				if view.IsFavorite {
					got[view.ID] = *view.FavoritePosition
				}
			}
			return got
		}
		if got := positions(); got[c.ID] != 0 || got[a.ID] != 1 || got[b.ID] != 2 {
			t.Fatalf("positions = %v", got)
		}
		var audits int64
		if err := database.Pool().QueryRowContext(ctx, "SELECT COUNT(*) FROM audit_events WHERE action = 'saved_view.favorites_changed'").
			Scan(&audits); err != nil || audits != 3 {
			t.Fatalf("favorite audits = %d, %v", audits, err)
		}
		expectInvalid(t, store.ReorderFavorites(ctx, f.ws, f.member, []id.ID{a.ID, b.ID}, "r"), "view_ids")
		expectInvalid(t, store.ReorderFavorites(ctx, f.ws, f.member, []id.ID{a.ID, a.ID, b.ID}, "r"), "view_ids")
		if err := store.ReorderFavorites(ctx, f.ws, f.member, []id.ID{b.ID, a.ID, c.ID}, "r"); err != nil {
			t.Fatal(err)
		}
		if got := positions(); got[b.ID] != 0 || got[a.ID] != 1 || got[c.ID] != 2 {
			t.Fatalf("reordered positions = %v", got)
		}
		// another member's favorites are their own; [] matches a member with none
		if err := store.ReorderFavorites(ctx, f.ws, f.other, []id.ID{}, "r"); err != nil {
			t.Fatal(err)
		}
		expectErr(t, store.SetFavorite(ctx, f.ws, f.other, a.ID, true, "r"), tasks.ErrNotFound)
	})
}

func TestPreferencesAndProjectOrderArePerCaller(t *testing.T) {
	testdb.EachBackend(t, func(t *testing.T, database *db.Database) {
		f := setup(t, database)
		ctx, store := context.Background(), NewStore(database)
		for _, key := range []string{"mine", "project:x", "preset:nope", "project:", "all:x"} {
			_, err := store.GetPreference(ctx, f.ws, f.member, key)
			expectInvalid(t, err, "page_key")
		}
		_, err := store.GetPreference(ctx, f.ws, f.member, "all")
		expectErr(t, err, tasks.ErrNotFound)
		// a private project the member does not see gets no row
		_, err = store.PutPreference(ctx, f.ws, f.member, "project:"+f.private.String(), state(t, defaultState))
		expectErr(t, err, tasks.ErrNotFound)
		for _, key := range []string{"all", "preset:my_week", "project:" + f.project.String()} {
			if _, err := store.PutPreference(ctx, f.ws, f.member, key, state(t, defaultState)); err != nil {
				t.Fatal(key, err)
			}
		}
		saved, err := store.GetPreference(ctx, f.ws, f.member, "all")
		if err != nil || saved.State == nil || saved.StateError != nil {
			t.Fatalf("preference = %+v, %v", saved, err)
		}
		_, err = store.GetPreference(ctx, f.ws, f.other, "all")
		expectErr(t, err, tasks.ErrNotFound)

		expectInvalid(t, store.SetProjectOrder(ctx, f.ws, f.member, []id.ID{f.private}), "project_ids")
		expectInvalid(t, store.SetProjectOrder(ctx, f.ws, f.member, []id.ID{f.project, f.project}), "project_ids")
		if err := store.SetProjectOrder(ctx, f.ws, f.owner, []id.ID{f.private, f.project}); err != nil {
			t.Fatal(err)
		}
		order, err := store.ProjectOrder(ctx, f.ws, f.owner)
		if err != nil || len(order) != 2 || order[0] != f.private {
			t.Fatalf("owner's order = %v, %v", order, err)
		}
		mine, err := store.ProjectOrder(ctx, f.ws, f.member)
		if err != nil || len(mine) != 0 {
			t.Fatalf("member's order = %v, %v", mine, err)
		}
	})
}
