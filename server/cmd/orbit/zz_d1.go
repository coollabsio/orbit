package main

import (
	"context"
	"errors"
	"fmt"
	"os"
	"strings"

	"github.com/coollabsio/orbit/server/internal/identity"
	"github.com/coollabsio/orbit/server/internal/platform/backup"
	"github.com/coollabsio/orbit/server/internal/platform/config"
	"github.com/coollabsio/orbit/server/internal/platform/db"
	"github.com/coollabsio/orbit/server/internal/platform/timestamp"
)

// The identity commands: setup-token init/rotate, root show/set, recovery-link. main.go's switch
// dispatches "setup-token init", "setup-token rotate", "root show", "root set" and "recovery-link" here, and
// parseArgs takes --email as a value flag.

const recoveryLinkMillis = 30 * 60 * 1_000

// runIdentityCommand runs path with --origin (c.origin) and --email; it prints the result and returns the exit code.
func runIdentityCommand(path string, c *cli, email *string) int {
	if email == nil && (path == "root set" || path == "recovery-link") {
		fmt.Fprintf(os.Stderr, "error: the following required arguments were not provided:\n  --email <EMAIL>\n\n"+
			"Usage: orbit %s --email <EMAIL>\n\nFor more information, try '--help'.\n", path)
		return 2
	}
	ctx := context.Background()
	output, err := identityCommand(ctx, path, c, email)
	if err != nil {
		fmt.Fprintln(os.Stderr, failureMessage(err.Error()))
		return 1
	}
	if output != "" {
		fmt.Println(output)
	}
	return 0
}

func identityCommand(ctx context.Context, path string, c *cli, email *string) (string, error) {
	cfg, err := effectiveConfig(c)
	if err != nil {
		return "", err
	}
	dbConfig := db.ForData(cfg.Data)
	dbConfig.Access = db.Shared
	database, err := db.Open(ctx, dbConfig)
	if err != nil {
		return "", err
	}
	defer database.Close()
	if err := migrateUnlessShared(ctx, cfg, database); err != nil {
		return "", err
	}
	store := identity.NewStore(database)
	origin := cfg.HTTP.PublicOrigin
	if c.origin != nil {
		origin = *c.origin
	}
	origin = strings.TrimRight(origin, "/")
	now := timestamp.Now()
	switch path {
	case "setup-token init":
		token, err := store.InitializeSetupToken(ctx, now)
		if err != nil {
			return "", err
		}
		if token == "" {
			return "setup token already exists or setup is complete", nil
		}
		return origin + "/setup?token=" + token, nil
	case "setup-token rotate":
		token, _, err := store.RotateSetupToken(ctx, now)
		if errors.Is(err, identity.ErrInvalidCredential) {
			return "", errors.New("session or token is invalid or expired")
		}
		if err != nil {
			return "", err
		}
		return origin + "/setup?token=" + token, nil
	case "root show":
		root, err := store.RootEmail(ctx)
		if err != nil {
			return "", err
		}
		if root == "" {
			return "no root user yet: complete setup first", nil
		}
		return root, nil
	case "root set":
		previous, err := store.SetRootAsOperator(ctx, *email, now)
		if err != nil {
			if errors.Is(err, identity.ErrSetupIncomplete) || errors.Is(err, identity.ErrNoSuchAccount) {
				return "", err
			}
			return "", errors.New("identity repository is unavailable")
		}
		trimmed := strings.TrimSpace(*email)
		if previous != nil && !strings.EqualFold(*previous, trimmed) {
			return fmt.Sprintf("%s is now the root user; %s stays an instance admin", trimmed, *previous), nil
		}
		return trimmed + " is the root user", nil
	case "recovery-link":
		account, err := store.FindByEmail(ctx, *email)
		if err != nil {
			return "", err
		}
		if account == nil || account.Suspended {
			return "", errors.New("active account not found")
		}
		token := identity.GenerateOpaqueToken()
		if err := store.StoreRecoveryTokenAudited(ctx, account.ID, token, now+recoveryLinkMillis,
			"operator-cli"); err != nil {
			return "", err
		}
		return origin + "/recovery?token=" + token, nil
	}
	return "", fmt.Errorf("unknown command %s", path)
}

// migrateUnlessShared: SQLite migrates as the CLI opens it; a shared Postgres database must already be current,
// so a newer CLI does not change the schema under running servers.
func migrateUnlessShared(ctx context.Context, cfg config.Config, database *db.Database) error {
	runner, err := db.Embedded(version)
	if err != nil {
		return err
	}
	if cfg.Data.DatabaseURL == "" {
		_, err := db.RunGuarded(ctx, database, runner.WithPreMigrationBackup(backup.PreMigrationBackup(cfg, version)))
		return err
	}
	pending, err := runner.Pending(ctx, database)
	if err != nil {
		return err
	}
	if len(pending) > 0 {
		return errors.New("the database needs migrations: run `orbit migrate run` first")
	}
	return nil
}
