package main

import (
	"fmt"
	"os"
	"os/exec"
	"path/filepath"
	"regexp"
	"strconv"
	"strings"
	"sync"
	"time"
)

// ReplayOptions are the flags of `diffharness replay`.
type ReplayOptions struct {
	Scenarios   []string
	Snapshot    string // SQLite base; default <scenario>.base.sqlite
	Attachments string // folder copied into each side's attachments
	Backups     string // folder copied into each side's backups (a snapshot made before the run)
	PGTemplate  string // Postgres database to copy for each side instead of SQLite
	ABin, BBin  string
	EnvPort     int
	Prefixes    []string
	Vars        map[string]string
	NoDB        bool
	Keep        bool
	Verbose     bool
	BSQL        string // statements run on B's database before it starts (plants a difference)
	Config      *Config
}

// replay runs each scenario on two fresh servers and prints one report per scenario. It returns the worst
// exit code.
func replay(opts ReplayOptions) (int, error) {
	worst := 0
	for _, path := range opts.Scenarios {
		code, err := replayOne(opts, path)
		if err != nil {
			return 2, fmt.Errorf("%s: %w", path, err)
		}
		if code == 1 || (code == 3 && worst == 0) {
			worst = code
		}
	}
	return worst, nil
}

var setupTokenPattern = regexp.MustCompile(`\S*/setup\?token=([A-Za-z0-9_\-.~]+)`)

func replayOne(opts ReplayOptions, path string) (code int, err error) {
	scenario, err := loadScenario(path)
	if err != nil {
		return 2, err
	}
	env, err := baseEnv(opts.EnvPort)
	if err != nil {
		return 2, err
	}
	dir, err := os.MkdirTemp("", "diffh-")
	if err != nil {
		return 2, err
	}
	if opts.Keep {
		fmt.Printf("work dir: %s\n", dir)
	} else {
		defer os.RemoveAll(dir)
	}
	vars := map[string]string{}
	for k, v := range scenario.Vars {
		vars[k] = v
	}
	for k, v := range opts.Vars {
		vars[k] = v
	}
	vars["origin"] = scenario.Origin

	stores, setupToken, cleanup, err := prepareStores(opts, scenario, path, dir, env)
	defer cleanup()
	if err != nil {
		return 2, err
	}
	if opts.BSQL != "" {
		if err := stores[1].applySQL(opts.BSQL); err != nil {
			return 2, fmt.Errorf("--b-sql: %w", err)
		}
	}

	start := time.Now()
	servers := make([]*Server, 2)
	errs := make([]error, 2)
	var wait sync.WaitGroup
	for i, bin := range []string{opts.ABin, opts.BBin} {
		wait.Add(1)
		go func() {
			defer wait.Done()
			name := string(rune('a' + i))
			servers[i], errs[i] = startServer(strings.ToUpper(name), bin, filepath.Join(dir, name), stores[i], env,
				scenario.Origin)
		}()
	}
	wait.Wait()
	defer func() {
		for _, server := range servers {
			if server != nil {
				server.Stop()
			}
		}
	}()
	for _, err := range errs {
		if err != nil {
			return 2, err
		}
	}
	fmt.Printf("replay %s (%d steps): A=%s %s, B=%s %s\n", scenario.Name, len(scenario.Steps), opts.ABin,
		servers[0].URL, opts.BBin, servers[1].URL)

	sides := [2]*Side{}
	for i := range sides {
		sides[i] = newSide(servers[i], scenario, vars, newNormalizer(start, opts.Config))
		if setupToken != "" {
			sides[i].subst[scenario.SetupToken] = setupToken
		}
	}
	report := &Report{}
	connPath := map[string]string{}
	for i, step := range scenario.Steps {
		if step.Kind == KindWSOpen {
			connPath[step.Conn] = step.Path
		}
		a := sides[0].do(step)
		b := sides[1].do(step)
		if opts.Verbose {
			fmt.Printf("   step %d %s: A=%d%s B=%d%s\n", i+1, stepTitle(step), a.Status, errorNote(a)+toolNote(a), b.Status, errorNote(b)+toolNote(b))
		}
		if step.Kind == KindHTTP && step.Want != nil && a.Status != step.Want.Status {
			report.Drift = append(report.Drift, fmt.Sprintf("step %d %s: recorded %d, A %d", i+1, stepTitle(step),
				step.Want.Status, a.Status))
		}
		routePath := step.Path
		if step.Kind != KindHTTP && step.Kind != KindWSOpen {
			routePath = connPath[step.Conn]
		}
		if !matchesPrefix(opts.Prefixes, routePath) {
			continue
		}
		report.Compared++
		if routeNotFound(b) && !routeNotFound(a) {
			report.NotPorted = append(report.NotPorted, stepTitle(step))
			continue
		}
		if strings.HasPrefix(b.Err, "unknown variable") && a.Err == "" {
			// An earlier step that B failed did not give the value this one needs.
			report.Blocked = append(report.Blocked, fmt.Sprintf("step %d %s", i+1, stepTitle(step)))
			continue
		}
		if lines := compareObservations(opts.Config, sides[0].norm, sides[1].norm, a, b); len(lines) > 0 {
			title := stepTitle(step)
			if step.Name != "" {
				title += " (" + step.Name + ")"
			}
			report.Steps = append(report.Steps, StepReport{Index: i + 1, Title: title, Lines: lines})
		}
	}
	for _, side := range sides {
		side.closeAll()
	}
	// Let jobs that the last requests started finish before the servers stop and the dump runs.
	time.Sleep(time.Second)
	for i, server := range servers {
		server.Stop()
		servers[i] = nil
	}
	if !opts.NoDB {
		dumps := make([]map[string]Table, 2)
		for i := range dumps {
			if dumps[i], err = dumpStore(stores[i], opts.Config, sides[i].norm); err != nil {
				return 2, fmt.Errorf("dump %c: %w", 'A'+i, err)
			}
		}
		report.Tables, report.TablesDiffering = diffDumps(dumps[0], dumps[1])
	}
	report.Print()
	return report.ExitCode(), nil
}

// freshBase makes a new database with `setup-token init`, as `just e2e` does, and returns its setup token
// and URL.
func freshBase(bin, path, origin string, env []string) (string, string, error) {
	cmd := exec.Command(bin, "--database", path, "setup-token", "init", "--origin", origin)
	cmd.Env = env
	out, err := cmd.CombinedOutput()
	if err != nil {
		return "", "", fmt.Errorf("setup-token init: %w: %s", err, out)
	}
	match := setupTokenPattern.FindSubmatch(out)
	if match == nil {
		return "", "", fmt.Errorf("setup-token init printed no setup URL")
	}
	return string(match[1]), strings.TrimSpace(string(match[0])), nil
}

func errorNote(o *Observation) string {
	if o.Err == "" {
		return ""
	}
	return " (" + o.Err + ")"
}

// toolNote marks an MCP result with isError, so that -v shows which tool calls succeeded.
func toolNote(o *Observation) string {
	if n, _ := strconv.Atoi(os.Getenv("DIFFH_BODY")); n > 0 && o.Payload.JSON != nil {
		text := string(o.Payload.JSON)
		if len(text) > n {
			text = text[:n]
		}
		return " " + text
	}
	if o.Payload.JSON != nil && strings.Contains(string(o.Payload.JSON), `"isError":true`) {
		return " [isError]"
	}
	return ""
}

func routeNotFound(o *Observation) bool {
	return o.Status == 404 && o.Payload.JSON != nil && strings.Contains(string(o.Payload.JSON), `"route_not_found"`)
}

// prepareStores gives each side its own copy of one base database. It returns the setup token of a fresh
// base, and a cleanup that drops Postgres copies.
func prepareStores(opts ReplayOptions, scenario *Scenario, path, dir string, env []string) ([2]Store, string, func(), error) {
	var stores [2]Store
	cleanup := func() {}
	if opts.PGTemplate != "" {
		var made []string
		cleanup = func() {
			for _, name := range made {
				if err := pgDrop(name); err != nil {
					fmt.Fprintf(os.Stderr, "drop %s: %v\n", name, err)
				}
			}
		}
		for i := range stores {
			name := fmt.Sprintf("diffh_%c_%d_%d", 'a'+i, os.Getpid(), time.Now().UnixNano()%1_000_000)
			if err := pgCopy(opts.PGTemplate, name); err != nil {
				return stores, "", cleanup, err
			}
			made = append(made, name)
			stores[i] = Store{PGName: name}
		}
		return stores, "", cleanup, copyData(opts, dir)
	}

	base := filepath.Join(dir, "base.sqlite")
	setupToken := ""
	snapshot := opts.Snapshot
	if snapshot == "" {
		if candidate := strings.TrimSuffix(path, ".json") + ".base.sqlite"; fileExists(candidate) {
			snapshot = candidate
		}
	}
	switch {
	case snapshot != "":
		if err := sqliteBackup(snapshot, base); err != nil {
			return stores, "", cleanup, err
		}
	case scenario.SetupToken != "":
		token, _, err := freshBase(opts.ABin, base, scenario.Origin, env)
		if err != nil {
			return stores, "", cleanup, err
		}
		setupToken = token
	default:
		return stores, "", cleanup, fmt.Errorf("no base database: pass --snapshot or --pg-template")
	}
	for i := range stores {
		sideDir := filepath.Join(dir, string(rune('a'+i)))
		if err := os.MkdirAll(sideDir, 0o755); err != nil {
			return stores, "", cleanup, err
		}
		stores[i] = Store{SQLitePath: filepath.Join(sideDir, "orbit.sqlite")}
		if err := sqliteBackup(base, stores[i].SQLitePath); err != nil {
			return stores, "", cleanup, err
		}
	}
	return stores, setupToken, cleanup, copyData(opts, dir)
}

// copyData copies --attachments and --backups into each side's data folder.
func copyData(opts ReplayOptions, dir string) error {
	if err := copyFolder(opts.Attachments, dir, "attachments"); err != nil {
		return err
	}
	return copyFolder(opts.Backups, dir, "backups")
}

func copyFolder(src, dir, name string) error {
	if src == "" {
		return nil
	}
	for _, side := range []string{"a", "b"} {
		target := filepath.Join(dir, side)
		if err := os.MkdirAll(target, 0o755); err != nil {
			return err
		}
		if out, err := exec.Command("cp", "-a", src, filepath.Join(target, name)).CombinedOutput(); err != nil {
			return fmt.Errorf("copy %s: %v: %s", name, err, out)
		}
	}
	return nil
}

func fileExists(path string) bool {
	_, err := os.Stat(path)
	return err == nil
}
