package admin

import (
	"context"
	"errors"
	"testing"

	"github.com/coollabsio/orbit/server/internal/platform/db"
	"github.com/coollabsio/orbit/server/internal/platform/id"
	"github.com/coollabsio/orbit/server/internal/platform/jobs"
	"github.com/coollabsio/orbit/server/internal/platform/timestamp"
	"github.com/coollabsio/orbit/server/internal/testdb"
)

type accounts struct {
	root, admin, member, other id.ID
}

func exec(t *testing.T, database *db.Database, query string, args ...any) {
	t.Helper()
	if _, err := database.Pool().ExecContext(context.Background(), query, args...); err != nil {
		t.Fatal(err)
	}
}

func scalar(t *testing.T, database *db.Database, query string, args ...any) int64 {
	t.Helper()
	var n int64
	if err := database.Pool().QueryRowContext(context.Background(), query, args...).Scan(&n); err != nil {
		t.Fatal(err)
	}
	return n
}

// setup: the root user, an instance admin the root chose, and two members.
func setup(t *testing.T, database *db.Database) accounts {
	a := accounts{root: testdb.User(t, database, "root@example.com"), admin: testdb.User(t, database, "admin@example.com"),
		member: testdb.User(t, database, "member@example.com"), other: testdb.User(t, database, "other@example.com")}
	exec(t, database, "UPDATE users SET installation_admin = 1 WHERE id = $1 OR id = $2", a.root, a.admin)
	exec(t, database, "INSERT INTO installation_state (id, initialized, root_user_id) VALUES (1, 1, $1) "+
		"ON CONFLICT (id) DO UPDATE SET initialized = 1, root_user_id = excluded.root_user_id", a.root)
	return a
}

func TestWhoMayManageWhom(t *testing.T) {
	testdb.EachBackendNamed(t, "go_d1b_admin_", func(t *testing.T, database *db.Database) {
		ctx, now := context.Background(), timestamp.Now()
		a := setup(t, database)
		store := NewAccountStore(database)
		for _, c := range []struct {
			name          string
			actor, target id.ID
			want          error
		}{
			{"a member is no admin", a.member, a.other, ErrForbidden},
			{"nobody suspends the root account", a.admin, a.root, ErrRootAccount},
			{"only the root user suspends another admin", a.admin, a.admin, ErrRootAccount},
			{"an unknown account", a.root, id.New(), ErrUserNotFound},
		} {
			if err := store.SetSuspended(ctx, c.actor, c.target, true, "r", now); !errors.Is(err, c.want) {
				t.Errorf("%s: got %v, want %v", c.name, err, c.want)
			}
		}
		// The refusal of a non-admin is audited; the other refusals write nothing.
		if n := scalar(t, database, "SELECT COUNT(*) FROM audit_events WHERE action = 'account.suspension_denied'"); n != 1 {
			t.Fatalf("suspension_denied rows = %d", n)
		}
		if n := scalar(t, database, "SELECT COUNT(*) FROM users WHERE suspended_at IS NOT NULL"); n != 0 {
			t.Fatalf("suspended = %d", n)
		}

		// An admin suspends a member: the member's sessions end. A suspended admin can do nothing.
		testdb.Session(t, database, a.member)
		if err := store.SetSuspended(ctx, a.admin, a.member, true, "r", now); err != nil {
			t.Fatal(err)
		}
		if n := scalar(t, database, "SELECT COUNT(*) FROM sessions WHERE user_id = $1 AND revoked_at IS NULL", a.member); n != 0 {
			t.Fatalf("live sessions of a suspended account = %d", n)
		}
		if err := store.SetInstanceAdmin(ctx, a.root, a.member, true, "r", now); !errors.Is(err, ErrSuspended) {
			t.Fatalf("admin for a suspended account: %v", err)
		}
		if err := store.SetSuspended(ctx, a.root, a.admin, true, "r", now); err != nil {
			t.Fatal(err)
		}
		if err := store.SetSuspended(ctx, a.admin, a.member, false, "r", now); !errors.Is(err, ErrForbidden) {
			t.Fatalf("a suspended admin reinstates: %v", err)
		}

		// Only the root user chooses admins, never for the root account.
		if err := store.SetInstanceAdmin(ctx, a.admin, a.other, true, "r", now); !errors.Is(err, ErrRootRequired) {
			t.Fatalf("an admin chooses an admin: %v", err)
		}
		if err := store.SetInstanceAdmin(ctx, a.root, a.root, false, "r", now); !errors.Is(err, ErrRootAccount) {
			t.Fatalf("the root account loses admin: %v", err)
		}
		if err := store.SetInstanceAdmin(ctx, a.root, a.other, true, "r", now); err != nil {
			t.Fatal(err)
		}

		// Recovery links and two-factor resets: not for one's own account, nor a suspended or deleted one.
		if _, err := store.IssueRecoveryToken(ctx, a.root, a.root, "t", now, "r"); !errors.Is(err, ErrOwnAccount) {
			t.Fatalf("own recovery link: %v", err)
		}
		if _, err := store.IssueRecoveryToken(ctx, a.root, a.member, "t", now, "r"); !errors.Is(err, ErrSuspended) {
			t.Fatalf("recovery link of a suspended account: %v", err)
		}
		exec(t, database, "UPDATE users SET deleted_at = $1 WHERE id = $2", now, a.member)
		if _, err := store.ResetTwoFactor(ctx, a.root, a.member, "r"); !errors.Is(err, ErrDeleted) {
			t.Fatalf("reset of a deleted account: %v", err)
		}

		// An admin changes their own email; the same address or a taken one is refused.
		if _, err := store.ChangeEmail(ctx, a.other, a.other, " OTHER@example.com ", nil, "r", now); !errors.Is(err, ErrSameEmail) {
			t.Fatalf("same email: %v", err)
		}
		if _, err := store.ChangeEmail(ctx, a.other, a.other, "root@example.com", nil, "r", now); !errors.Is(err, ErrEmailTaken) {
			t.Fatalf("taken email: %v", err)
		}
		if _, err := store.ChangeEmail(ctx, a.other, a.other, "new@example.com", nil, "r", now); err != nil {
			t.Fatal(err)
		}
	})
}

func TestAlertsOpenEmailOnceAndEnd(t *testing.T) {
	testdb.EachBackendNamed(t, "go_d1b_admin_", func(t *testing.T, database *db.Database) {
		ctx := context.Background()
		alerts := NewAdminAlerts(database, nil)
		alerts.Raise(ctx, BackupFailed, "first")
		alerts.Raise(ctx, BackupFailed, "second")
		open, err := alerts.Open(ctx)
		if err != nil {
			t.Fatal(err)
		}
		if len(open) != 1 || open[0].Message != "second" || open[0].Link != "/admin/backups" {
			t.Fatalf("open = %+v", open)
		}
		// The email of an open alert is claimed once.
		if n := scalar(t, database, "SELECT COUNT(*) FROM instance_alerts WHERE emailed_at IS NOT NULL"); n != 1 {
			t.Fatalf("emailed = %d", n)
		}
		if resolved, err := alerts.TryResolve(ctx, BackupFailed); err != nil || !resolved {
			t.Fatalf("dismiss = %v %v", resolved, err)
		}
		if resolved, err := alerts.TryResolve(ctx, BackupFailed); err != nil || resolved {
			t.Fatalf("second dismiss = %v %v", resolved, err)
		}
		// A problem that comes back opens the alert again, with a new email.
		exec(t, database, "UPDATE instance_alerts SET emailed_at = 1")
		alerts.Raise(ctx, BackupFailed, "again")
		if open, _ := alerts.Open(ctx); len(open) != 1 || open[0].Message != "again" {
			t.Fatalf("reopened = %+v", open)
		}
		if n := scalar(t, database, "SELECT COUNT(*) FROM instance_alerts WHERE emailed_at > 1"); n != 1 {
			t.Fatalf("emailed after reopen = %d", n)
		}
		// A kind that shows only in the app is never emailed.
		alerts.Raise(ctx, DnsRecordLeft, "left")
		if n := scalar(t, database, "SELECT COUNT(*) FROM instance_alerts WHERE kind = 'dns_record_left' "+
			"AND emailed_at IS NOT NULL"); n != 0 {
			t.Fatalf("dns_record_left emailed")
		}
	})
}

func TestSettingsRules(t *testing.T) {
	testdb.EachBackendNamed(t, "go_d1b_admin_", func(t *testing.T, database *db.Database) {
		ctx, now := context.Background(), timestamp.Now()
		a := setup(t, database)
		self := NewSettingsStore(database, false, nil)
		cloud := NewSettingsStore(database, true, nil)
		if err := self.SetRegistrationOpen(ctx, a.root, true, "r", now); !errors.Is(err, ErrEmailNotConfigured) {
			t.Fatalf("open without a mail server: %v", err)
		}
		// Self-hosted, a sign-in provider confirms new emails; Orbit Cloud needs the mail server.
		exec(t, database, "INSERT INTO sign_in_providers (provider, client_id, client_secret, created_at, updated_at) "+
			"VALUES ('github', 'id', $1, $2, $2)", []byte{1}, now)
		if err := cloud.SetRegistrationOpen(ctx, a.root, true, "r", now); !errors.Is(err, ErrEmailNotConfigured) {
			t.Fatalf("cloud open with a provider only: %v", err)
		}
		if err := self.SetRegistrationOpen(ctx, a.root, true, "r", now); err != nil {
			t.Fatal(err)
		}
		if err := self.SetOIDCProvision(ctx, a.root, true, "r", now); !errors.Is(err, ErrOIDCNotConfigured) {
			t.Fatalf("provision without OIDC: %v", err)
		}
		if err := cloud.ClearSMTP(ctx, a.root, "r", now); !errors.Is(err, ErrSMTPRequired) {
			t.Fatalf("cloud clears SMTP: %v", err)
		}
		// Removing the mail server closes registration.
		if err := self.ClearSMTP(ctx, a.root, "r", now); err != nil {
			t.Fatal(err)
		}
		if open := scalar(t, database, "SELECT registration_open FROM instance_settings WHERE id = 1"); open != 0 {
			t.Fatal("registration stayed open")
		}
		if err := self.SaveStorageOptions(ctx, a.root, true, false, "off", nil, "r", now); !errors.Is(err, ErrStorageNotConfigured) {
			t.Fatalf("attachments in S3 without a bucket: %v", err)
		}
		// A secret is required the first time a provider is saved.
		if err := self.SaveSignInProvider(ctx, a.root, "google", "id", nil, nil, "r", now); !errors.Is(err, ErrSecretRequired) {
			t.Fatalf("first save without a secret: %v", err)
		}

		// Job limits equal to the defaults remove the row, so later default changes reach the kind.
		two, three := uint32(3), uint32(1)
		kind := adjustableJobKinds()[0]
		if err := self.SaveJobLimits(ctx, a.root, []jobKindChange{{kind: kind,
			limits: jobs.JobLimits{Concurrency: &two, WorkspaceConcurrency: &three}}}, "r", now); err != nil {
			t.Fatal(err)
		}
		if n := scalar(t, database, "SELECT COUNT(*) FROM job_limits"); n != 1 {
			t.Fatalf("job_limits rows = %d", n)
		}
		if err := self.SaveJobLimits(ctx, a.root, []jobKindChange{{kind: kind, limits: kind.DefaultLimits()}}, "r",
			now); err != nil {
			t.Fatal(err)
		}
		if n := scalar(t, database, "SELECT COUNT(*) FROM job_limits"); n != 0 {
			t.Fatalf("job_limits rows after the defaults = %d", n)
		}
	})
}

func TestOnlyANewerReleaseIsAnUpdate(t *testing.T) {
	for _, c := range []struct {
		latest string
		newer  bool
	}{{"0.6.0", true}, {"0.5.2", true}, {"0.5.1", false}, {"0.5.1-rc.1", false}, {"0.4.9", false},
		{"0.5.10", true}, {"01.0.0", false}} {
		latest, ok := parseSemver(c.latest)
		running, _ := parseSemver("0.5.1")
		if got := ok && latest.compare(running) > 0; got != c.newer {
			t.Errorf("%s newer = %v", c.latest, got)
		}
	}
}
