package tokenapi

// Saved task views and the token user's view favorites.
//
// Views, and favorites even more, belong to a person: a service-account token gets ForbiddenError. A view whose
// filter names a project outside the grant is hidden (not listed; reads and writes answer not found), and a create
// or update cannot name such a project. Reads need tasks:read, writes tasks:write.

import (
	"bytes"
	"context"
	"errors"
	"slices"

	"github.com/coollabsio/orbit/server/internal/apitokens"
	"github.com/coollabsio/orbit/server/internal/platform/id"
	"github.com/coollabsio/orbit/server/internal/taskfilter"
	"github.com/coollabsio/orbit/server/internal/tasks"
	"github.com/coollabsio/orbit/server/internal/views"
)

// maxOrderIDs is the upper bound for one favorites reorder, as the web route has.
const maxOrderIDs = 500

const (
	serviceAccountViews     = "A service-account token has no saved views or favorites: they belong to a person. Use a personal API token."
	viewProjectOutsideGrant = "The view's filter names a project that this token is not approved for"
)

// SavedViews is the views the token user sees (their personal ones and every workspace view), by name.
func (a *Authorized) SavedViews(ctx context.Context) ([]views.SavedViewRecord, error) {
	if err := a.viewScope(apitokens.TasksRead); err != nil {
		return nil, err
	}
	p := a.principal
	all, err := views.NewStore(a.api.db).ListViews(ctx, p.WorkspaceID, p.ActorID)
	if err != nil {
		return nil, taskErr(err)
	}
	out := []views.SavedViewRecord{}
	for _, view := range all {
		if a.viewInGrant(view.State) {
			out = append(out, view)
		}
	}
	return out, nil
}

func (a *Authorized) SavedView(ctx context.Context, viewID id.ID) (views.SavedViewRecord, error) {
	if err := a.viewScope(apitokens.TasksRead); err != nil {
		return views.SavedViewRecord{}, err
	}
	return a.grantedView(ctx, viewID)
}

func (a *Authorized) CreateView(ctx context.Context, input views.ViewCreate) (views.SavedViewRecord, error) {
	if err := a.viewScope(apitokens.TasksWrite); err != nil {
		return views.SavedViewRecord{}, err
	}
	if !a.viewInGrant(&input.State) {
		return views.SavedViewRecord{}, invalid(viewProjectOutsideGrant)
	}
	p := a.principal
	view, err := views.NewStore(a.api.db).CreateView(ctx, p.WorkspaceID, p.ActorID, input, a.requestID)
	return view, viewError(err)
}

// UpdateView changes a view that the token user may edit. Only the view's owner may change its visibility.
func (a *Authorized) UpdateView(ctx context.Context, viewID id.ID, input views.ViewUpdate) (views.SavedViewRecord, error) {
	if err := a.viewScope(apitokens.TasksWrite); err != nil {
		return views.SavedViewRecord{}, err
	}
	if !a.viewInGrant(input.State) {
		return views.SavedViewRecord{}, invalid(viewProjectOutsideGrant)
	}
	if _, err := a.grantedView(ctx, viewID); err != nil {
		return views.SavedViewRecord{}, err
	}
	p := a.principal
	view, err := views.NewStore(a.api.db).UpdateView(ctx, p.WorkspaceID, p.ActorID, viewID, input, a.requestID)
	return view, viewError(err)
}

func (a *Authorized) DeleteView(ctx context.Context, viewID id.ID) error {
	if err := a.viewScope(apitokens.TasksWrite); err != nil {
		return err
	}
	if _, err := a.grantedView(ctx, viewID); err != nil {
		return err
	}
	p := a.principal
	return viewError(views.NewStore(a.api.db).DeleteView(ctx, p.WorkspaceID, p.ActorID, viewID, a.requestID))
}

// SetViewFavorite adds the view to the end of the token user's favorites, or takes it out. Idempotent.
func (a *Authorized) SetViewFavorite(ctx context.Context, viewID id.ID, favorite bool) error {
	if err := a.viewScope(apitokens.TasksWrite); err != nil {
		return err
	}
	if _, err := a.grantedView(ctx, viewID); err != nil {
		return err
	}
	p := a.principal
	return taskErr(views.NewStore(a.api.db).SetFavorite(ctx, p.WorkspaceID, p.ActorID, viewID, favorite, a.requestID))
}

// ReorderViewFavorites reorders the token user's favorites. viewIDs lists every favorite that SavedViews shows,
// in the new order; favorites hidden from the token keep their places.
func (a *Authorized) ReorderViewFavorites(ctx context.Context, viewIDs []id.ID) error {
	if err := a.viewScope(apitokens.TasksWrite); err != nil {
		return err
	}
	if len(viewIDs) > maxOrderIDs {
		return invalid("view_ids has at most 500 IDs")
	}
	p := a.principal
	store := views.NewStore(a.api.db)
	all, err := store.ListViews(ctx, p.WorkspaceID, p.ActorID)
	if err != nil {
		return taskErr(err)
	}
	var favorites []views.SavedViewRecord
	for _, view := range all {
		if view.IsFavorite {
			favorites = append(favorites, view)
		}
	}
	slices.SortStableFunc(favorites, func(x, y views.SavedViewRecord) int {
		// A favorite without a position orders first.
		switch {
		case x.FavoritePosition == nil && y.FavoritePosition != nil:
			return -1
		case x.FavoritePosition != nil && y.FavoritePosition == nil:
			return 1
		case x.FavoritePosition != nil && *x.FavoritePosition != *y.FavoritePosition:
			if *x.FavoritePosition < *y.FavoritePosition {
				return -1
			}
			return 1
		}
		return compareIDs(x.ID, y.ID)
	})
	var expected []id.ID
	for _, view := range favorites {
		if a.viewInGrant(view.State) {
			expected = append(expected, view.ID)
		}
	}
	requested := slices.Clone(viewIDs)
	slices.SortFunc(requested, compareIDs)
	requested = slices.Compact(requested)
	slices.SortFunc(expected, compareIDs)
	if len(requested) != len(viewIDs) || !slices.Equal(requested, expected) {
		return invalid("view_ids must list each favorite view (is_favorite in list_views) exactly once")
	}
	// The shown favorites take the new order in their own slots; hidden ones stay put.
	order := make([]id.ID, 0, len(favorites))
	next := 0
	for _, view := range favorites {
		if a.viewInGrant(view.State) && next < len(viewIDs) {
			order = append(order, viewIDs[next])
			next++
		} else {
			order = append(order, view.ID)
		}
	}
	err = store.ReorderFavorites(ctx, p.WorkspaceID, p.ActorID, order, a.requestID)
	var invalidField *tasks.InvalidError
	if errors.As(err, &invalidField) {
		// A favorite changed between the read and the write.
		return invalid("The favorites changed meanwhile; list the views again and retry")
	}
	return taskErr(err)
}

func (a *Authorized) viewScope(scope apitokens.Scope) error {
	if err := a.need(scope); err != nil {
		return err
	}
	if a.principal.ServiceAccount != nil {
		return &ForbiddenError{Message: serviceAccountViews}
	}
	return nil
}

func (a *Authorized) grantedView(ctx context.Context, viewID id.ID) (views.SavedViewRecord, error) {
	p := a.principal
	view, err := views.NewStore(a.api.db).GetView(ctx, p.WorkspaceID, p.ActorID, viewID)
	if err != nil {
		return views.SavedViewRecord{}, taskErr(err)
	}
	if !a.viewInGrant(view.State) {
		return views.SavedViewRecord{}, ErrNotAvailable
	}
	return view, nil
}

// viewInGrant: every project that the filter names is approved. A state that no longer parses names none.
func (a *Authorized) viewInGrant(state *taskfilter.ViewState) bool {
	var projects []string
	if state != nil {
		filterProjects(state.Filter, &projects)
	}
	for _, raw := range projects {
		projectID, err := id.Parse(raw)
		if err != nil || !a.approved(projectID) {
			return false
		}
	}
	return true
}

// filterProjects collects the values of every project condition in the group and its subgroups.
func filterProjects(group taskfilter.FilterGroup, out *[]string) {
	for _, node := range group.Children {
		switch node := node.(type) {
		case taskfilter.FilterGroup:
			filterProjects(node, out)
		case *taskfilter.FilterGroup:
			filterProjects(*node, out)
		case taskfilter.Condition:
			conditionProjects(node, out)
		case *taskfilter.Condition:
			conditionProjects(*node, out)
		}
	}
}

func conditionProjects(condition taskfilter.Condition, out *[]string) {
	if condition.Field != taskfilter.FieldProject {
		return
	}
	switch value := condition.Value.(type) {
	case []any:
		for _, item := range value {
			text, _ := item.(string)
			*out = append(*out, text)
		}
	case string:
		*out = append(*out, value)
	case nil:
	default:
		// Not an ID: the token cannot have approved it.
		*out = append(*out, "")
	}
}

// viewError is view_error: the store's refusals with what the agent can do about them.
func viewError(err error) error {
	if err == nil {
		return nil
	}
	if errors.Is(err, tasks.ErrForbidden) {
		return &ForbiddenError{Message: "Only the view's owner, or a workspace owner or admin for a workspace view, may change it; only its owner may change its visibility"}
	}
	var field *tasks.InvalidError
	if errors.As(err, &field) {
		switch field.Field {
		case "name":
			return invalid("A view name has 1 to 80 characters")
		case "description":
			return invalid("A view description has at most 500 characters")
		case "icon":
			return invalid("icon is an icon name: ASCII letters, digits, - or _, up to 64 bytes")
		case "color":
			return invalid("color must be #rrggbb")
		}
	}
	return taskErr(err)
}

// compareIDs orders ids by their bytes.
func compareIDs(x, y id.ID) int {
	xb, yb := x.Bytes(), y.Bytes()
	return bytes.Compare(xb[:], yb[:])
}
