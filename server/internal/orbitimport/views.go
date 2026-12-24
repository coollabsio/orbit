package orbitimport

import (
	"context"
	"strings"

	"github.com/coollabsio/orbit/server/internal/platform/id"
	"github.com/coollabsio/orbit/server/internal/taskfilter"
	"github.com/coollabsio/orbit/server/internal/taskimport"
	"github.com/coollabsio/orbit/server/internal/views"
)

type savedView struct {
	ID          string           `json:"id"`
	Name        string           `json:"name"`
	Description string           `json:"description"`
	Icon        *string          `json:"icon"`
	Color       *string          `json:"color"`
	Visibility  views.Visibility `json:"visibility"`
	State       any              `json:"state"`
}

// Only import views alongside projects. Never broaden a filter by removing an unresolved condition.
func (s *Service) importViews(ctx context.Context, r *run, list []savedView, fields fieldMap) error {
	if !r.full() || len(r.selection.ProjectIDs) == 0 || len(list) == 0 {
		return nil
	}
	ids := map[string]string{}
	rows, err := s.db.Pool().QueryContext(ctx, "SELECT source_id,orbit_id FROM orbit_import_links WHERE workspace_id = $1 AND source_workspace_id = $2 AND scope = $3 AND kind IN ('project','status','cycle','milestone','label','task_field')", r.workspaceID, r.sourceWorkspaceID, r.linkScope)
	if err != nil {
		return err
	}
	for rows.Next() {
		var source, target string
		if err := rows.Scan(&source, &target); err != nil {
			rows.Close()
			return err
		}
		ids[source] = target
	}
	rows.Close()
	if err := rows.Err(); err != nil {
		return err
	}
	for source, person := range r.people {
		if person.email != nil {
			if member, ok := r.members[strings.ToLower(*person.email)]; ok {
				ids[source] = member.String()
			}
		}
	}
	for _, field := range fields {
		for option, target := range field.optionIDs {
			ids[option] = target
		}
	}
	store := views.NewStore(s.db)
	r.report.ViewFailures = nil
	failed := func(title string) {
		if len(r.report.ViewFailures) < maxFailuresListed {
			r.report.ViewFailures = append(r.report.ViewFailures, Failure{Kind: "saved_view", Title: title, Error: "The saved view has an invalid filter or references data that was not imported."})
		}
	}
	for _, view := range list {
		if stop, err := s.shouldStop(ctx, r); err != nil {
			return err
		} else if stop {
			return taskimport.Stopped(r.job)
		}
		if view.ID == "" || (view.Visibility != views.Personal && view.Visibility != views.Workspace) {
			continue
		}
		linked, err := s.linked(ctx, r, "saved_view", view.ID)
		if err != nil {
			return err
		}
		if linked != nil {
			continue
		}
		missing := false
		rewriteStrings(view.State, func(text string) (string, bool) {
			if target, ok := ids[text]; ok {
				return target, true
			}
			if _, err := id.Parse(text); err == nil {
				missing = true
			}
			return "", false
		})
		state, err := taskfilter.ParseViewStateValue(view.State)
		if err != nil || missing {
			failed(view.Name)
			continue
		}
		viewID := id.New()
		if err := s.recordLink(ctx, r, "saved_view", view.ID, viewID); err != nil {
			return err
		}
		_, err = store.CreateViewWithID(ctx, r.workspaceID, r.userID, viewID, views.ViewCreate{Name: view.Name, Description: view.Description, Color: view.Color, Icon: view.Icon, Visibility: view.Visibility, State: state}, r.requestID)
		if err != nil {
			if failureOf(err).Kind != taskimport.Item {
				return err
			}
			failed(view.Name)
		}
	}
	return nil
}
