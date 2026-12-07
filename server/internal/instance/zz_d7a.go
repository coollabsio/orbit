package instance

// D7a (mail admin routes) needs these parts of InstanceSettingsRepository.

import (
	"context"

	"github.com/coollabsio/orbit/server/internal/audit"
	"github.com/coollabsio/orbit/server/internal/platform/id"
	"github.com/coollabsio/orbit/server/internal/platform/timestamp"
)

// MailWorkspaceProvidersEnabled: workspace admins may set up their own mail providers (on by default; Orbit Cloud
// turns it off). Off stops new ones only: existing workspace providers keep receiving.
func (s *Store) MailWorkspaceProvidersEnabled(ctx context.Context) (bool, error) {
	var enabled int64
	err := s.db.Pool().QueryRowContext(ctx,
		"SELECT mail_workspace_providers_enabled FROM instance_settings WHERE id = 1").Scan(&enabled)
	return enabled == 1, err
}

// SetMailSwitches sets mail on or off for the installation and whether workspaces may add their own providers;
// nil leaves a switch as it is. Audit instance.mail_updated with the switches that were given.
func (s *Store) SetMailSwitches(ctx context.Context, actorID id.ID, mailEnabled, workspaceProvidersEnabled *bool,
	requestID string, now timestamp.Millis) error {
	tx, err := s.db.ImmediateTransaction(ctx)
	if err != nil {
		return err
	}
	defer tx.Rollback()
	changed := map[string]any{}
	for _, item := range []struct {
		column, field string
		value         *bool
	}{
		{"mail_enabled", "mail_enabled", mailEnabled},
		{"mail_workspace_providers_enabled", "workspace_providers_enabled", workspaceProvidersEnabled},
	} {
		if item.value == nil {
			continue
		}
		var flag int64
		if *item.value {
			flag = 1
		}
		if _, err := tx.ExecContext(ctx, "UPDATE instance_settings SET "+item.column+" = $1, updated_at = $2 "+
			"WHERE id = 1", flag, now.Int64()); err != nil {
			return err
		}
		changed[item.field] = *item.value
	}
	if len(changed) == 0 {
		return nil
	}
	if err := audit.RecordGlobal(ctx, tx, audit.Entry{ActorID: &actorID, Action: "instance.mail_updated",
		Outcome: audit.Success, ResourceType: "installation", RequestID: requestID, Metadata: changed,
		Now: now}); err != nil {
		return err
	}
	return tx.Commit()
}
