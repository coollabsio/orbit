package assistant

import (
	"context"
	"encoding/json"
	"errors"
	"time"

	"github.com/coollabsio/orbit/server/internal/apitokens"
	"github.com/coollabsio/orbit/server/internal/mcp"
	"github.com/coollabsio/orbit/server/internal/platform/id"
)

// The automation tools (spec §8): writes that wait for the member's approval (Decide), with a receipt that says the
// schedule in words. They are core: a member asks for a schedule in any conversation, but not in an automation's own
// run, so a run cannot make or change schedules.
const (
	ToolCreateAutomation = "create_automation"
	ToolListAutomations  = "list_automations"
	ToolUpdateAutomation = "update_automation"
	automationGroup      = "automations"
)

const (
	scheduleSchema = `"schedule":{"type":"string","description":"A five-field cron: minute hour day-of-month month ` +
		`day-of-week (0-6 from Sunday). At most hourly: the minute is one number. '0 9 * * 1' is Mondays at 9:00, ` +
		`'30 8 * * 1-5' weekdays at 8:30, '0 7 1 * *' the 1st of each month at 7:00."}`
	timezoneSchema = `"timezone":{"type":"string","description":"An IANA time zone such as Europe/Berlin. Leave it out ` +
		`for the member's own."}`
	nameSchema        = `"name":{"type":"string","maxLength":80,"description":"A short name the member recognizes."}`
	instructionSchema = `"instruction":{"type":"string","maxLength":2000,"description":"What to do on each run, ` +
		`written as the member's request. Say where the result goes (a doc, a comment, a channel) when it should not ` +
		`only come back to the member."}`
)

func registerAutomationTools(b *mcp.Toolbox, store *Store) {
	b.Register(mcp.ToolDef{Name: ToolCreateAutomation, Group: automationGroup, Core: true, Touches: touchesNothing,
		Renders: "AutomationReceipt",
		InputSchema: json.RawMessage(`{"type":"object","additionalProperties":false,"required":["name","instruction",` +
			`"schedule"],"properties":{` + nameSchema + `,` + instructionSchema + `,` + scheduleSchema + `,` + timezoneSchema + `}}`),
		Description: "Schedule an instruction that the assistant runs for the member, as them, at most hourly. Only " +
			"when the member asks for something recurring. Each run is a new conversation; the member gets the " +
			"answer in their inbox, and approvals for risky changes."},
		func(ctx context.Context, p *apitokens.Principal, args json.RawMessage) (any, error) {
			var in AutomationInput
			if err := json.Unmarshal(args, &in); err != nil {
				return nil, errors.New("invalid arguments")
			}
			if in.Timezone == nil || *in.Timezone == "" {
				zone, err := store.memberZone(ctx, p.WorkspaceID, p.ActorID)
				if err != nil {
					return nil, err
				}
				in.Timezone = &zone
			}
			created, err := store.CreateAutomation(ctx, p.WorkspaceID, p.ActorID, in, time.Now())
			return created, automationError(err)
		})
	b.Register(mcp.ToolDef{Name: ToolListAutomations, Group: automationGroup, Core: true, Touches: touchesNothing,
		Annotations: mcp.Annotations{ReadOnly: true},
		InputSchema: json.RawMessage(`{"type":"object","additionalProperties":false,"properties":{}}`),
		Description: "List the member's automations with their ids, schedules and next runs."},
		func(ctx context.Context, p *apitokens.Principal, _ json.RawMessage) (any, error) {
			list, err := store.ListAutomations(ctx, p.WorkspaceID, p.ActorID)
			return map[string]any{"automations": list}, err
		})
	b.Register(mcp.ToolDef{Name: ToolUpdateAutomation, Group: automationGroup, Core: true, Touches: touchesNothing,
		Renders: "AutomationReceipt",
		InputSchema: json.RawMessage(`{"type":"object","additionalProperties":false,"required":["automation_id"],` +
			`"properties":{"automation_id":{"type":"string","description":"An id from list_automations."},` + nameSchema +
			`,` + instructionSchema + `,` + scheduleSchema + `,` + timezoneSchema +
			`,"enabled":{"type":"boolean","description":"false pauses it; true resumes it."}}}`),
		Description: "Change, pause or resume one of the member's automations. Send only the fields that change."},
		func(ctx context.Context, p *apitokens.Principal, args json.RawMessage) (any, error) {
			var in struct {
				AutomationID string `json:"automation_id"`
				AutomationInput
			}
			if err := json.Unmarshal(args, &in); err != nil {
				return nil, errors.New("invalid arguments")
			}
			automation, err := id.Parse(in.AutomationID)
			if err != nil {
				return nil, automationError(ErrNotFound)
			}
			saved, err := store.UpdateAutomation(ctx, p.WorkspaceID, p.ActorID, automation, in.AutomationInput, time.Now())
			return saved, automationError(err)
		})
}

// automationError is what the model reads when an automation tool fails.
func automationError(err error) error {
	switch {
	case err == nil:
		return nil
	case errors.Is(err, ErrAutomationLimit):
		return errors.New("The member keeps 20 automations already. They can delete some in Account settings → Assistant.")
	case errors.Is(err, ErrNotFound):
		return errors.New("There is no such automation.")
	}
	return err
}

// memberZone is the member's time zone, UTC when they set none.
func (s *Store) memberZone(ctx context.Context, ws, user id.ID) (string, error) {
	f, err := s.facts(ctx, ws, user)
	if err != nil || f.TimeZone == "" {
		return "UTC", err
	}
	if _, err := loadZone(f.TimeZone); err != nil {
		return "UTC", nil
	}
	return f.TimeZone, nil
}

// checkAutomationCall refuses before the approval an automation call that saving would refuse: a bad name,
// instruction, schedule or time zone, or an automation that is not the member's. The member then never approves a
// change that fails. The time zone a call leaves out is the member's own, read when it runs.
func (s *Store) checkAutomationCall(ctx context.Context, p *apitokens.Principal, tool string, input json.RawMessage) error {
	switch tool {
	case ToolCreateAutomation:
		var in AutomationInput
		if err := json.Unmarshal(input, &in); err != nil {
			return errors.New("invalid arguments")
		}
		if in.Timezone == nil || *in.Timezone == "" {
			utc := "UTC"
			in.Timezone = &utc
		}
		if in.Name == nil || in.Instruction == nil || in.Schedule == nil {
			return errors.New("An automation needs a name, an instruction and a schedule.")
		}
		a := Automation{Enabled: true}
		return automationError(a.apply(in, time.Now()))
	case ToolUpdateAutomation:
		var in struct {
			AutomationID string `json:"automation_id"`
			AutomationInput
		}
		if err := json.Unmarshal(input, &in); err != nil {
			return errors.New("invalid arguments")
		}
		automation, err := id.Parse(in.AutomationID)
		if err != nil {
			return automationError(ErrNotFound)
		}
		a, err := s.GetAutomation(ctx, p.WorkspaceID, p.ActorID, automation)
		if err != nil {
			return automationError(err)
		}
		return automationError(a.apply(in.AutomationInput, time.Now()))
	}
	return nil
}
