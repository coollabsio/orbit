package databases

// Form views (spec P3 item 16, D-P3-4). Members who can read a database fill a form of chosen
// properties, and each answer becomes a new row that they created. There are no public forms. The layout is the
// view's config (ViewConfig.Form), so it follows the view edit rules; a submission is a row write, so it also
// works on a locked database.

import (
	"context"
	"database/sql"
	"fmt"
	"sort"
	"strings"
	"unicode/utf8"

	"github.com/coollabsio/orbit/server/internal/platform/id"
	"github.com/coollabsio/orbit/server/internal/platform/timestamp"
)

const (
	// MaxSubmissionsPerHour: submissions of one member in one workspace per hour (spec section 19).
	MaxSubmissionsPerHour = 30
	hourMillis            = 60 * 60 * 1_000
	maxTitleAnswerChars   = 500
	// formSubmitted is the audit action of a submission; the rate limit counts these.
	formSubmitted = "database.form_submitted"
)

// FormAnswer is one answer of a submission: a property id and its JSON value (nil for null).
type FormAnswer struct {
	PropertyID id.ID
	Value      any
}

// FormSubmission is one member's answers to a form view, by property id.
type FormSubmission struct {
	ViewID  id.ID
	Answers []FormAnswer
}

// SubmitForm adds a new row (last in manual order) from a form view's answers, created by actorID, in one
// transaction with the form's checks.
func (s *Store) SubmitForm(ctx context.Context, workspaceID, databaseID, actorID id.ID, submission FormSubmission,
	requestID string, now timestamp.Millis) (DatabaseRow, error) {
	tx, err := s.db.ImmediateTransaction(ctx)
	if err != nil {
		return DatabaseRow{}, err
	}
	defer tx.Rollback()
	if _, err := open(ctx, tx, workspaceID, databaseID, actorID); err != nil {
		return DatabaseRow{}, err
	}
	var input NewRow
	if err := admitForm(ctx, tx, workspaceID, databaseID, actorID, submission, &input, now); err != nil {
		return DatabaseRow{}, err
	}
	row, err := insertRowInTx(ctx, tx, id.New(), workspaceID, databaseID, actorID, input, nil, requestID, now)
	if err != nil {
		return DatabaseRow{}, err
	}
	if err := recordWith(ctx, tx, workspaceID, actorID, formSubmitted, databaseID, map[string]any{
		"row_id": row.ID.String(), "view_id": submission.ViewID.String()}, requestID, now); err != nil {
		return DatabaseRow{}, err
	}
	return row, tx.Commit()
}

// admitForm runs inside the submission's write transaction: it refuses a closed form and a member over the hourly
// limit, then checks the answers against the questions and puts them into input. Answers to properties the form
// does not ask for and empty required answers are 422 answers.<id>.
func admitForm(ctx context.Context, tx *sql.Tx, workspaceID, databaseID, actorID id.ID, submission FormSubmission,
	input *NewRow, now timestamp.Millis) error {
	properties, err := propertiesInTx(ctx, tx, databaseID)
	if err != nil {
		return err
	}
	views, err := viewsInTx(ctx, tx, databaseID, allViews, properties)
	if err != nil {
		return err
	}
	var form *FormConfig
	for _, view := range views {
		if view.ID == submission.ViewID && view.Type == ViewForm {
			form = view.Config.Form
			break
		}
	}
	if form == nil {
		return ErrViewNotFound
	}
	if form.Access == FormClosed {
		return ErrFormClosed
	}
	var recent int64
	if err := tx.QueryRowContext(ctx, "SELECT CAST(COUNT(*) AS BIGINT) FROM audit_events WHERE workspace_id = $1 "+
		"AND occurred_at > $2 AND actor_id = $3 AND action = $4", workspaceID.String(), int64(now)-hourMillis,
		actorID.String(), formSubmitted).Scan(&recent); err != nil {
		return err
	}
	if recent >= MaxSubmissionsPerHour {
		return ErrFormRateLimit
	}
	answers := make(map[id.ID]any, len(submission.Answers))
	for _, answer := range submission.Answers {
		answers[answer.PropertyID] = answer.Value
	}
	for _, question := range form.Questions {
		invalid := fieldError("answers." + question.PropertyID.String())
		property := findProperty(properties, question.PropertyID)
		if property == nil {
			continue
		}
		raw := answers[question.PropertyID]
		delete(answers, question.PropertyID)
		var filled bool
		if property.Kind.Type == TypeTitle {
			title := ""
			switch value := raw.(type) {
			case nil:
			case string:
				title = strings.TrimFunc(value, isRustWhitespace)
			default:
				return invalid
			}
			if utf8.RuneCountInString(title) > maxTitleAnswerChars {
				return invalid
			}
			input.Title = title
			filled = title != ""
		} else {
			value, err := parseValue(property.Kind, raw)
			if err != nil {
				return invalid
			}
			if value != nil {
				input.Values = append(input.Values, RawValue{PropertyID: property.ID, Value: raw})
			}
			filled = value != nil
		}
		if question.Required && !filled {
			return invalid
		}
	}
	if len(answers) > 0 {
		// Name the lowest id: a map walk would name an arbitrary one.
		left := make([]string, 0, len(answers))
		for propertyID := range answers {
			left = append(left, propertyID.String())
		}
		sort.Strings(left)
		return fieldError(fmt.Sprintf("answers.%s", left[0]))
	}
	return nil
}
