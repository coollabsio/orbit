// Command diffharness proves that two Orbit servers behave the same: it records real sessions against the Rust
// server, replays them against two servers that start from the same database, and reports the differences.
// See README.md.
package main

import (
	"flag"
	"fmt"
	"os"
	"os/exec"
	"path/filepath"
	"strings"
)

const usage = `diffharness compares two Orbit servers (Rust and Go) on recorded traffic.

Usage:
  diffharness record  --out FILE.json (--snapshot DB | --target URL) [flags]
  diffharness replay  [flags] SCENARIO.json...
  diffharness routes  [flags]

Run "diffharness <command> -h" for the flags. Exit codes: 0 same, 1 differences, 2 harness error,
3 only routes that B does not serve yet (route_not_found).`

func main() {
	if len(os.Args) < 2 {
		fmt.Fprintln(os.Stderr, usage)
		os.Exit(2)
	}
	var (
		code int
		err  error
	)
	switch os.Args[1] {
	case "record":
		err = recordCommand(os.Args[2:])
	case "replay":
		code, err = replayCommand(os.Args[2:])
	case "routes":
		code, err = routesCommand(os.Args[2:])
	case "dbdiff":
		code, err = dbdiffCommand(os.Args[2:])
	default:
		fmt.Fprintln(os.Stderr, usage)
		os.Exit(2)
	}
	if err != nil {
		fmt.Fprintln(os.Stderr, "diffharness:", err)
		os.Exit(2)
	}
	os.Exit(code)
}

// listFlag is a repeatable or comma-separated flag.
type listFlag []string

func (l *listFlag) String() string { return strings.Join(*l, ",") }
func (l *listFlag) Set(value string) error {
	for _, item := range strings.Split(value, ",") {
		if item = strings.TrimSpace(item); item != "" {
			*l = append(*l, item)
		}
	}
	return nil
}

type mapFlag map[string]string

func (m mapFlag) String() string { return "" }
func (m mapFlag) Set(value string) error {
	name, v, ok := strings.Cut(value, "=")
	if !ok {
		return fmt.Errorf("want name=value, got %q", value)
	}
	m[name] = v
	return nil
}

func repoRoot() string {
	out, err := exec.Command("git", "rev-parse", "--show-toplevel").Output()
	if err != nil {
		wd, _ := os.Getwd()
		return wd
	}
	return strings.TrimSpace(string(out))
}

func defaultConfig(root string) string {
	return filepath.Join(root, "server", "tools", "diffharness", "config.json")
}

// goBinary builds the Go server into the temp folder when --b-bin is "go".
func goBinary(root, bin string) (string, error) {
	if bin != "go" {
		return bin, nil
	}
	out := filepath.Join(os.TempDir(), fmt.Sprintf("diffh-orbit-go-%d", os.Getpid()))
	args := []string{"build", "-o", out}
	// Rust always embeds the web build; without it Go's pages and its CSP (the inline script hash) differ.
	if _, err := os.Stat(filepath.Join(root, "apps", "web", "dist", "orbit-build.json")); err == nil {
		args = append(args, "-tags", "webdist")
	}
	cmd := exec.Command("go", append(args, "./server/cmd/orbit")...)
	cmd.Dir = root
	cmd.Stdout, cmd.Stderr = os.Stderr, os.Stderr
	if err := cmd.Run(); err != nil {
		return "", fmt.Errorf("go build ./server/cmd/orbit: %w", err)
	}
	return out, nil
}

func recordCommand(args []string) error {
	root := repoRoot()
	flags := flag.NewFlagSet("record", flag.ExitOnError)
	opts := RecordOptions{}
	prefixes := listFlag{}
	flags.StringVar(&opts.Out, "out", "", "scenario file to write")
	flags.StringVar(&opts.Listen, "listen", "127.0.0.1:24099", "address of the recording proxy")
	flags.StringVar(&opts.Target, "target", "", "URL of a running server to record (no base snapshot is kept)")
	flags.StringVar(&opts.Snapshot, "snapshot", "", "SQLite database: start --a-bin on a copy and keep the copy as <out>.base.sqlite")
	flags.StringVar(&opts.ABin, "a-bin", filepath.Join(root, "target/debug/orbit"), "server binary for --snapshot")
	flags.IntVar(&opts.EnvPort, "env-port", 24011, "copy ORBIT_* from the process on this port (0: from this shell only)")
	flags.StringVar(&opts.Origin, "origin", "", "public origin of the web app in front of the proxy (required)")
	flags.StringVar(&opts.Name, "name", "", "scenario name (default: file name)")
	flags.BoolVar(&opts.Fresh, "fresh", false, "start on a fresh database made by `setup-token init` (like just e2e)")
	flags.StringVar(&opts.SetupURLFile, "setup-url-file", "", "with --fresh: write the setup URL here")
	flags.Var(&prefixes, "record-prefix", "paths to record (default /api/,/oauth/,/mcp,/mail/f/)")
	_ = flags.Parse(args)
	if opts.Out == "" || opts.Origin == "" {
		return fmt.Errorf("--out and --origin are required")
	}
	opts.Prefixes = prefixes
	if len(opts.Prefixes) == 0 {
		opts.Prefixes = []string{"/api/", "/oauth/", "/mcp", "/mail/f/"}
	}
	return record(opts)
}

func replayCommand(args []string) (int, error) {
	root := repoRoot()
	flags := flag.NewFlagSet("replay", flag.ExitOnError)
	opts := ReplayOptions{Vars: map[string]string{}}
	var configPath string
	prefixes := listFlag{}
	flags.StringVar(&opts.Snapshot, "snapshot", "", "SQLite base database (default: <scenario>.base.sqlite, or a fresh one for a setup scenario)")
	flags.StringVar(&opts.Attachments, "attachments", "", "attachments folder copied for each side")
	flags.StringVar(&opts.Backups, "backups", "", "backups folder copied for each side")
	flags.StringVar(&opts.PGTemplate, "pg-template", "", "run both sides on Postgres copies of this database (CREATE DATABASE ... TEMPLATE)")
	flags.StringVar(&opts.ABin, "a-bin", filepath.Join(root, "target/debug/orbit"), "server A (reference)")
	flags.StringVar(&opts.BBin, "b-bin", "go", `server B; "go" builds ./server/cmd/orbit`)
	flags.IntVar(&opts.EnvPort, "env-port", 24011, "copy ORBIT_* from the process on this port (0: from this shell only)")
	flags.Var(&prefixes, "prefix", "report only steps whose route starts with this ({id} for ids); repeatable")
	flags.Var(mapFlag(opts.Vars), "var", "scenario variable name=value; repeatable")
	flags.BoolVar(&opts.Verbose, "v", false, "print the status of every step on both sides")
	flags.BoolVar(&opts.NoDB, "no-db", false, "skip the database comparison")
	flags.BoolVar(&opts.Keep, "keep", false, "keep the work folder (databases and server logs)")
	flags.StringVar(&opts.BSQL, "b-sql", "", "SQL run on B's database before it starts (plants a difference)")
	flags.StringVar(&configPath, "config", defaultConfig(root), "comparison config")
	flags.DurationVar(&frameWait, "frame-wait", frameWait, "how long ws_recv waits for a server frame")
	_ = flags.Parse(args)
	opts.Scenarios = flags.Args()
	opts.Prefixes = prefixes
	if len(opts.Scenarios) == 0 {
		return 2, fmt.Errorf("name at least one scenario file")
	}
	cfg, err := loadConfig(configPath)
	if err != nil {
		return 2, err
	}
	opts.Config = cfg
	if opts.BBin, err = goBinary(root, opts.BBin); err != nil {
		return 2, err
	}
	return replay(opts)
}

func routesCommand(args []string) (int, error) {
	root := repoRoot()
	flags := flag.NewFlagSet("routes", flag.ExitOnError)
	opts := RoutesOptions{}
	prefixes := listFlag{}
	flags.StringVar(&opts.OpenAPI, "openapi", filepath.Join(root, "packages/api/src/generated/openapi.json"), "route list")
	flags.StringVar(&opts.AURL, "a-url", "", "running server A (with --b-url: start nothing)")
	flags.StringVar(&opts.BURL, "b-url", "", "running server B")
	flags.StringVar(&opts.ABin, "a-bin", filepath.Join(root, "target/debug/orbit"), "server A (reference)")
	flags.StringVar(&opts.BBin, "b-bin", "go", `server B; "go" builds ./server/cmd/orbit`)
	flags.StringVar(&opts.Snapshot, "snapshot", filepath.Join(root, "data/orbit.sqlite"), "SQLite database copied for each server")
	flags.IntVar(&opts.EnvPort, "env-port", 24011, "copy ORBIT_* from the process on this port (0: from this shell only)")
	flags.StringVar(&opts.Origin, "origin", "http://127.0.0.1:8888", "origin both servers run with")
	flags.Var(&prefixes, "prefix", "probe only routes that start with this; repeatable")
	flags.BoolVar(&opts.ShowPorted, "show-ported", false, "also list the routes that answer the same")
	_ = flags.Parse(args)
	opts.Prefixes = prefixes
	var err error
	if opts.AURL == "" || opts.BURL == "" {
		if opts.BBin, err = goBinary(root, opts.BBin); err != nil {
			return 2, err
		}
	}
	return routes(opts)
}
