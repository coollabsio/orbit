// Command orbit is the Orbit server and operations CLI.
package main

import (
	"context"
	"fmt"
	"os"
	"os/signal"
	"strconv"
	"strings"
	"syscall"

	"github.com/coollabsio/orbit/server/internal/platform/backup"
	"github.com/coollabsio/orbit/server/internal/platform/config"
	"github.com/coollabsio/orbit/server/internal/platform/db"
)

// version is the app version that schema_migrations records. A release build sets it with
// -ldflags "-X main.version=<version>".
var version = "0.6.0"

// commands are the subcommands, with their own subcommands.
var commands = map[string][]string{
	"serve":         nil,
	"healthcheck":   nil,
	"config":        {"check", "show"},
	"migrate":       {"status", "run"},
	"backup":        {"create", "list", "verify", "restore"},
	"attachments":   {"compress", "forget-bucket"},
	"db-reset":      nil,
	"seed":          nil,
	"db":            nil,
	"recovery-link": nil,
	"root":          {"show", "set"},
	"openapi":       nil,
	"setup-token":   {"init", "rotate"},
	"push-relay":    {"healthcheck"},
	"version":       nil,
}

const usage = `Orbit server and operations CLI

Usage: orbit [OPTIONS] <COMMAND>

Commands:
  serve, healthcheck, config, migrate, backup, attachments, db-reset, seed, db,
  recovery-link, root, openapi, setup-token, push-relay, version

Options:
      --database <DATABASE>
      --attachments <ATTACHMENTS>
      --attachment-max-file-bytes <ATTACHMENT_MAX_FILE_BYTES>
      --attachment-max-request-bytes <ATTACHMENT_MAX_REQUEST_BYTES>
      --backups <BACKUPS>
  -h, --help  Print help`

// cli is the parsed command line: the global path overrides and the command words and flags.
type cli struct {
	database, attachments, backups *string
	maxFileBytes, maxRequestBytes  *uint64
	// The value flags of one command: serve --listen/--origin, openapi --output.
	listen, origin, output, email *string
	words                         []string
	flags                         map[string]bool
}

// usageError is a command line that does not parse; the exit code is 2.
type usageError string

func parseArgs(args []string) (*cli, error) {
	c := &cli{flags: map[string]bool{}}
	stringFlags := map[string]**string{"--database": &c.database, "--attachments": &c.attachments, "--backups": &c.backups,
		"--email": &c.email, "--listen": &c.listen, "--origin": &c.origin, "--output": &c.output}
	numbers := map[string]**uint64{"--attachment-max-file-bytes": &c.maxFileBytes,
		"--attachment-max-request-bytes": &c.maxRequestBytes}
	for i := 0; i < len(args); i++ {
		arg := args[i]
		if !isFlag(arg) {
			c.words = append(c.words, arg)
			continue
		}
		name, value, hasValue := cutFlag(arg)
		target, isString := stringFlags[name]
		number, isNumber := numbers[name]
		if !isString && !isNumber {
			c.flags[arg] = true
			continue
		}
		if !hasValue {
			if i+1 >= len(args) {
				return nil, usageError(fmt.Sprintf("a value is required for '%s' but none was supplied", name))
			}
			i++
			value = args[i]
		}
		if isString {
			*target = &value
			continue
		}
		parsed, err := strconv.ParseUint(value, 10, 64)
		if err != nil {
			return nil, usageError(fmt.Sprintf("invalid value '%s' for '%s': invalid digit found in string", value, name))
		}
		*number = &parsed
	}
	return c, nil
}

func isFlag(arg string) bool { return strings.HasPrefix(arg, "-") && arg != "-" }

func cutFlag(arg string) (string, string, bool) {
	name, value, ok := strings.Cut(arg, "=")
	return name, value, ok
}

func (e usageError) Error() string { return "error: " + string(e) }

func main() {
	os.Exit(run(os.Args[1:]))
}

func run(args []string) int {
	if exit := checkArgs(args); exit != nil {
		return printClapExit(exit)
	}
	parsed, err := parseArgs(args)
	if err != nil {
		fmt.Fprintln(os.Stderr, err)
		return 2
	}
	if parsed.flags["-h"] || parsed.flags["--help"] {
		fmt.Println(usage)
		return 0
	}
	if len(parsed.words) == 0 {
		fmt.Fprintln(os.Stderr, usage)
		return 2
	}
	command := parsed.words[0]
	subcommands, known := commands[command]
	if !known {
		fmt.Fprintf(os.Stderr, "error: unrecognized subcommand '%s'\n\n%s\n", command, usage)
		return 2
	}
	path := command
	if subcommands != nil && (len(parsed.words) > 1 || !rootCommand.sub(command).runsAlone) {
		if len(parsed.words) < 2 || !contains(subcommands, parsed.words[1]) {
			fmt.Fprintf(os.Stderr, "error: 'orbit %s' requires a subcommand: %s\n", command, strings.Join(subcommands, ", "))
			return 2
		}
		path += " " + parsed.words[1]
	}
	extra := len(strings.Fields(path))
	if backupTakesID(path) {
		extra++
	}
	if len(parsed.words) > extra {
		fmt.Fprintf(os.Stderr, "error: unexpected argument '%s' found\n", parsed.words[extra])
		return 2
	}

	switch path {
	case "backup create", "backup list", "backup verify", "backup restore":
		return runBackupCommand(path, parsed)
	case "version":
		fmt.Println(version)
		return 0
	case "serve", "healthcheck", "openapi":
		return runServerCommand(path, parsed)
	case "push-relay", "push-relay healthcheck":
		return runPushRelay(path, parsed)
	case "setup-token init", "setup-token rotate", "root show", "root set", "recovery-link":
		return runIdentityCommand(path, parsed, parsed.email)
	case "config check", "config show", "attachments compress", "attachments forget-bucket", "db-reset", "seed", "db":
		return runDataCommand(path, parsed)
	case "migrate status", "migrate run":
	default:
		panic("orbit: no handler for the command " + path)
	}
	if parsed.listen != nil || parsed.origin != nil || parsed.output != nil {
		fmt.Fprintln(os.Stderr, "error: unexpected argument found")
		return 2
	}
	for flag := range parsed.flags {
		if path == "migrate run" && (flag == "--reset" || flag == "--seed" || flag == "--yes") {
			continue
		}
		fmt.Fprintf(os.Stderr, "error: unexpected argument '%s' found\n", flag)
		return 2
	}
	if parsed.flags["--reset"] || parsed.flags["--seed"] {
		return runDataCommand(path, parsed)
	}

	ctx, stop := signal.NotifyContext(context.Background(), os.Interrupt, syscall.SIGTERM)
	defer stop()
	output, err := migrate(ctx, parsed, path == "migrate status")
	if err != nil {
		fmt.Fprintln(os.Stderr, failureMessage(err.Error()))
		return 1
	}
	if output != "" {
		fmt.Println(output)
	}
	return 0
}

func contains(list []string, value string) bool {
	for _, item := range list {
		if item == value {
			return true
		}
	}
	return false
}

// effectiveConfig is the environment's configuration with the command line's path overrides.
func effectiveConfig(c *cli) (config.Config, error) {
	cfg, err := config.FromEnvironment(config.Environ())
	if err != nil {
		return cfg, err
	}
	if c.database != nil {
		cfg.Data.Database = *c.database
	}
	if c.attachments != nil {
		cfg.Data.Attachments = *c.attachments
	}
	if c.backups != nil {
		cfg.Data.Backups = *c.backups
	}
	if c.maxFileBytes != nil {
		cfg.Uploads.MaxFileBytes = *c.maxFileBytes
	}
	if c.maxRequestBytes != nil {
		cfg.Uploads.MaxRequestBytes = *c.maxRequestBytes
	}
	return cfg, cfg.Validate()
}

func migrate(ctx context.Context, c *cli, status bool) (string, error) {
	cfg, err := effectiveConfig(c)
	if err != nil {
		return "", err
	}
	// Opens the database next to running servers (a Postgres database only; SQLite is always alone).
	dbConfig := db.ForData(cfg.Data)
	dbConfig.Access = db.Shared
	database, err := db.Open(ctx, dbConfig)
	if err != nil {
		return "", err
	}
	defer database.Close()
	runner, err := db.Embedded(version)
	if err != nil {
		return "", err
	}
	if status {
		pending, err := runner.Pending(ctx, database)
		if err != nil {
			return "", err
		}
		if len(pending) == 0 {
			return "database schema is current", nil
		}
		versions := make([]string, len(pending))
		for i, p := range pending {
			versions[i] = strconv.FormatInt(p.Version, 10)
		}
		return "pending migrations: " + strings.Join(versions, ", "), nil
	}
	count, err := db.RunGuarded(ctx, database, runner.WithPreMigrationBackup(backup.PreMigrationBackup(cfg, version)))
	if err != nil {
		return "", err
	}
	return fmt.Sprintf("applied %d migration(s)", count), nil
}

func failureMessage(err string) string {
	return "orbit: " + err + "\nRecovery: stop any serving Orbit process, verify the configured paths, and retry; " +
		"no automatic repair was attempted."
}
