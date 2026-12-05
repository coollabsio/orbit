package tokenapi

// Row moves, row templates and formula previews.

import (
	"context"
	"strings"
	"unicode/utf8"

	"github.com/coollabsio/orbit/server/internal/apitokens"
	"github.com/coollabsio/orbit/server/internal/databases"
	"github.com/coollabsio/orbit/server/internal/platform/id"
	"github.com/coollabsio/orbit/server/internal/platform/timestamp"
)

const (
	maxExpressionChars = 10_000
	templateNameText   = "A template name has 1 to 200 characters"
)

// MoveDatabaseRow puts a row right after afterRowID (first when nil), and can change its values in the same
// write, for example its board column.
func (a *Authorized) MoveDatabaseRow(ctx context.Context, databaseID, rowID id.ID, afterRowID *id.ID,
	values map[string]any) (databases.AgentRow, error) {
	store, err := a.databaseStore(apitokens.DocsWrite)
	if err != nil {
		return databases.AgentRow{}, err
	}
	if afterRowID != nil && *afterRowID == rowID {
		return databases.AgentRow{}, invalid("after_row_id must be another row of the database")
	}
	p := a.principal
	input := []databases.RawValue{}
	if len(values) > 0 {
		if input, err = store.AgentValues(ctx, p.WorkspaceID, databaseID, p.ActorID, values); err != nil {
			return databases.AgentRow{}, databaseErr(err)
		}
	}
	ids := valueIDs(input)
	if _, err := store.MoveRow(ctx, p.WorkspaceID, databaseID, rowID, p.ActorID, afterRowID, input, a.requestID,
		timestamp.Now()); err != nil {
		return databases.AgentRow{}, databaseErr(databases.AgentValueError(err, values, ids))
	}
	row, err := store.AgentRow(ctx, p.WorkspaceID, databaseID, rowID, p.ActorID, a.api.webOrigin)
	return row, databaseErr(err)
}

func (a *Authorized) CreateDatabaseTemplate(ctx context.Context, databaseID id.ID, name string,
	from *id.ID) (databases.AgentTemplate, error) {
	store, err := a.databaseStore(apitokens.DocsWrite)
	if err != nil {
		return databases.AgentTemplate{}, err
	}
	name, err = validName(name, 200, templateNameText)
	if err != nil {
		return databases.AgentTemplate{}, err
	}
	p := a.principal
	template, err := store.CreateTemplate(ctx, p.WorkspaceID, databaseID, p.ActorID,
		databases.NewTemplate{Name: name, From: from}, a.requestID, timestamp.Now())
	if err != nil {
		return databases.AgentTemplate{}, databaseErr(err)
	}
	return databases.AgentTemplate{ID: template.ID, Name: template.Name}, nil
}

func (a *Authorized) UpdateDatabaseTemplate(ctx context.Context, databaseID, templateID id.ID, name *string,
	position *int64) (databases.AgentTemplate, error) {
	store, err := a.databaseStore(apitokens.DocsWrite)
	if err != nil {
		return databases.AgentTemplate{}, err
	}
	if name == nil && position == nil {
		return databases.AgentTemplate{}, invalid("Send name or position")
	}
	if position != nil && *position < 0 {
		return databases.AgentTemplate{}, invalid("position must be 0 or more")
	}
	changes := databases.TemplateChanges{Position: position}
	if name != nil {
		checked, err := validName(*name, 200, templateNameText)
		if err != nil {
			return databases.AgentTemplate{}, err
		}
		changes.Name = &checked
	}
	p := a.principal
	template, err := store.UpdateTemplate(ctx, p.WorkspaceID, databaseID, templateID, p.ActorID, changes, a.requestID,
		timestamp.Now())
	if err != nil {
		return databases.AgentTemplate{}, databaseErr(err)
	}
	return databases.AgentTemplate{ID: template.ID, Name: template.Name}, nil
}

func (a *Authorized) DeleteDatabaseTemplate(ctx context.Context, databaseID, templateID id.ID) error {
	store, err := a.databaseStore(apitokens.DocsWrite)
	if err != nil {
		return err
	}
	p := a.principal
	return databaseErr(store.DeleteTemplate(ctx, p.WorkspaceID, databaseID, templateID, p.ActorID, a.requestID,
		timestamp.Now()))
}

func (a *Authorized) PreviewDatabaseFormula(ctx context.Context, databaseID id.ID, expression string,
	propertyID *id.ID, tz *string) (databases.FormulaPreview, error) {
	store, err := a.databaseStore(apitokens.DocsRead)
	if err != nil {
		return databases.FormulaPreview{}, err
	}
	if strings.TrimSpace(expression) == "" || utf8.RuneCountInString(expression) > maxExpressionChars {
		return databases.FormulaPreview{}, invalid("expression has 1 to 10,000 characters")
	}
	p := a.principal
	scope, ok := databases.ScopeWithTZ(p.WorkspaceID, p.ActorID, tz)
	if !ok {
		return databases.FormulaPreview{}, invalid("tz must be an IANA time zone name such as Europe/Budapest")
	}
	preview, err := store.PreviewFormula(ctx, scope, databaseID, propertyID, expression)
	return preview, databaseErr(err)
}
