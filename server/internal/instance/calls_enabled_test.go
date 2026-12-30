package instance_test

import (
	"context"
	"testing"

	"github.com/coollabsio/orbit/server/internal/instance"
	"github.com/coollabsio/orbit/server/internal/platform/config"
	"github.com/coollabsio/orbit/server/internal/platform/db"
	"github.com/coollabsio/orbit/server/internal/testdb"
)

// Calls are off on a new server, as Mail is, until the root user turns them on; ORBIT_CALLS_ENABLED wins over both.
func TestCallsAreOffUntilTurnedOn(t *testing.T) {
	testdb.EachBackend(t, func(t *testing.T, database *db.Database) {
		ctx := context.Background()
		store := instance.NewStore(database)
		enabled := func() bool {
			t.Helper()
			on, err := store.CallsEnabled(ctx)
			if err != nil {
				t.Fatal(err)
			}
			return on
		}
		if enabled() {
			t.Fatal("calls are on by default")
		}
		if _, err := database.Pool().ExecContext(ctx, "UPDATE instance_settings SET calls_enabled = 1 WHERE id = 1"); err != nil {
			t.Fatal(err)
		}
		if !enabled() {
			t.Fatal("calls stay off after the switch")
		}
		off := false
		env, err := instance.EnvironmentFromConfig(config.InstanceConfig{Calls: config.CallsConfig{Enabled: &off}}, nil)
		if err != nil {
			t.Fatal(err)
		}
		env.Install(database)
		t.Cleanup(func() { (&instance.Environment{}).Install(database) })
		if enabled() {
			t.Fatal("ORBIT_CALLS_ENABLED=false does not win")
		}
	})
}
