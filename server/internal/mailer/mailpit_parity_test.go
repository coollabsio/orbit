package mailer

import (
	"context"
	"os"
	"testing"

	"github.com/coollabsio/orbit/server/internal/platform/db"
)

// TestMailpitParity sends the admin test email with the SMTP settings of the SQLite database in
// ORBIT_D7B_PARITY_DB to ORBIT_D7B_PARITY_TO, for a comparison with a message in Mailpit.
// Skipped without those variables.
func TestMailpitParity(t *testing.T) {
	path, to := os.Getenv("ORBIT_D7B_PARITY_DB"), os.Getenv("ORBIT_D7B_PARITY_TO")
	if path == "" || to == "" {
		t.Skip("set ORBIT_D7B_PARITY_DB and ORBIT_D7B_PARITY_TO")
	}
	ctx := context.Background()
	database, err := db.Open(ctx, db.NewConfig(path))
	if err != nil {
		t.Fatal(err)
	}
	defer database.Close()
	if err := New(database, nil, "http://127.0.0.1:24180", nil).Send(ctx, Test(to)); err != nil {
		t.Fatal(err)
	}
}
