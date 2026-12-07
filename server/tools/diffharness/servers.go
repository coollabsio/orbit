package main

import (
	"context"
	"database/sql"
	"errors"
	"fmt"
	"net"
	"net/http"
	"net/url"
	"os"
	"os/exec"
	"path/filepath"
	"regexp"
	"strconv"
	"strings"
	"syscall"
	"time"

	_ "github.com/jackc/pgx/v5/stdlib"
)

// devPostgres is the dev Postgres server. The harness only creates and drops its own diffh_* databases there.
const devPostgres = "postgres://orbit:orbit@127.0.0.1:15432"

// Store is one side's database: a SQLite file or a Postgres database made from a template.
type Store struct {
	SQLitePath string
	PGName     string
}

func (s Store) env() []string {
	if s.PGName != "" {
		return []string{"ORBIT_DATABASE_URL=" + devPostgres + "/" + s.PGName}
	}
	return nil
}

func (s Store) args() []string {
	if s.PGName != "" {
		return nil
	}
	return []string{"--database", s.SQLitePath}
}

// open opens the store read-only for the dump.
func (s Store) open() (*sql.DB, error) {
	if s.PGName != "" {
		return sql.Open("pgx", devPostgres+"/"+s.PGName)
	}
	return sql.Open("sqlite", "file:"+s.SQLitePath+"?mode=ro")
}

// sqliteBackup copies a SQLite database consistently, also while a server writes it.
func sqliteBackup(src, dst string) error {
	if _, err := os.Stat(src); err != nil {
		return err
	}
	out, err := exec.Command("sqlite3", "-readonly", src, ".backup '"+dst+"'").CombinedOutput()
	if err != nil {
		return fmt.Errorf("sqlite3 backup of %s: %v: %s", src, err, out)
	}
	return nil
}

var pgNamePattern = regexp.MustCompile(`^[a-z_][a-z0-9_]*$`)

// pgCopy creates database name from template. It refuses to touch the dev and main databases.
func pgCopy(template, name string) error {
	if !pgNamePattern.MatchString(template) || !strings.HasPrefix(name, "diffh_") {
		return fmt.Errorf("bad database name %q / %q", template, name)
	}
	return pgExec(fmt.Sprintf("CREATE DATABASE %s TEMPLATE %s", name, template))
}

func pgDrop(name string) error {
	if !strings.HasPrefix(name, "diffh_") {
		return fmt.Errorf("refusing to drop %q", name)
	}
	return pgExec(fmt.Sprintf("DROP DATABASE IF EXISTS %s WITH (FORCE)", name))
}

func pgExec(statement string) error {
	db, err := sql.Open("pgx", devPostgres+"/postgres")
	if err != nil {
		return err
	}
	defer db.Close()
	ctx, cancel := context.WithTimeout(context.Background(), 60*time.Second)
	defer cancel()
	_, err = db.ExecContext(ctx, statement)
	return err
}

// applySQL runs statements on a side's database before its server starts (used to plant a difference).
func (s Store) applySQL(statements string) error {
	if s.PGName != "" {
		db, err := s.openWritable()
		if err != nil {
			return err
		}
		defer db.Close()
		_, err = db.Exec(statements)
		return err
	}
	out, err := exec.Command("sqlite3", s.SQLitePath, statements).CombinedOutput()
	if err != nil {
		return fmt.Errorf("sqlite3: %v: %s", err, out)
	}
	return nil
}

func (s Store) openWritable() (*sql.DB, error) {
	return sql.Open("pgx", devPostgres+"/"+s.PGName)
}

// devEnv returns the ORBIT_* variables of the dev server that listens on port, without the ones that
// name its own database, files, ports and origin. Values are never printed.
func devEnv(port int) ([]string, error) {
	pid, err := listenerPID(port)
	if err != nil {
		return nil, err
	}
	raw, err := os.ReadFile(fmt.Sprintf("/proc/%d/environ", pid))
	if err != nil {
		return nil, err
	}
	var env []string
	for _, entry := range strings.Split(string(raw), "\x00") {
		name, _, _ := strings.Cut(entry, "=")
		if !strings.HasPrefix(name, "ORBIT_") || ownedByHarness(name) {
			continue
		}
		env = append(env, entry)
	}
	return env, nil
}

func ownedByHarness(name string) bool {
	if strings.HasPrefix(name, "ORBIT_DEV_") || strings.HasPrefix(name, "ORBIT_TEST_") {
		return true
	}
	switch name {
	case "ORBIT_DATABASE_PATH", "ORBIT_DATABASE_URL", "ORBIT_PUBLIC_ORIGIN", "ORBIT_ATTACHMENTS_PATH",
		"ORBIT_BACKUPS_PATH", "ORBIT_PORT", "ORBIT_BIND", "ORBIT_METRICS_LISTEN":
		return true
	}
	return false
}

var ssPID = regexp.MustCompile(`pid=(\d+)`)

func listenerPID(port int) (int, error) {
	out, err := exec.Command("ss", "-ltnpH", fmt.Sprintf("sport = :%d", port)).Output()
	if err != nil {
		return 0, err
	}
	match := ssPID.FindSubmatch(out)
	if match == nil {
		return 0, fmt.Errorf("no process listens on port %d (start the dev env, or pass --env-port 0 and set ORBIT_APP_KEY)", port)
	}
	return strconv.Atoi(string(match[1]))
}

// baseEnv is the environment both servers get: PATH and HOME of the harness, the dev server's ORBIT_*,
// then the harness's own ORBIT_* (which win).
func baseEnv(envPort int) ([]string, error) {
	env := []string{"PATH=" + os.Getenv("PATH"), "HOME=" + os.Getenv("HOME")}
	if envPort > 0 {
		dev, err := devEnv(envPort)
		if err != nil {
			return nil, err
		}
		env = append(env, dev...)
	}
	for _, entry := range os.Environ() {
		name, _, _ := strings.Cut(entry, "=")
		if strings.HasPrefix(name, "ORBIT_") && !ownedByHarness(name) {
			env = append(env, entry)
		}
	}
	return env, nil
}

// Server is one running orbit binary.
type Server struct {
	Name  string
	URL   string
	Store Store
	Log   string
	cmd   *exec.Cmd
	done  chan error
}

func freePort() (int, error) {
	listener, err := net.Listen("tcp", "127.0.0.1:0")
	if err != nil {
		return 0, err
	}
	defer listener.Close()
	return listener.Addr().(*net.TCPAddr).Port, nil
}

// startServer runs `bin serve` on a free loopback port with its own data folder in dir.
func startServer(name, bin, dir string, store Store, env []string, origin string) (*Server, error) {
	port, err := freePort()
	if err != nil {
		return nil, err
	}
	for _, sub := range []string{"attachments", "backups"} {
		if err := os.MkdirAll(filepath.Join(dir, sub), 0o755); err != nil {
			return nil, err
		}
	}
	args := append(store.args(), "--attachments", filepath.Join(dir, "attachments"), "--backups",
		filepath.Join(dir, "backups"), "serve", "--listen", fmt.Sprintf("127.0.0.1:%d", port), "--origin", origin)
	cmd := exec.Command(bin, args...)
	cmd.Env = append(append(append([]string{}, env...), store.env()...), "ORBIT_PUBLIC_ORIGIN="+origin)
	logPath := filepath.Join(dir, "server.log")
	logFile, err := os.Create(logPath)
	if err != nil {
		return nil, err
	}
	cmd.Stdout, cmd.Stderr = logFile, logFile
	cmd.SysProcAttr = &syscall.SysProcAttr{Setpgid: true, Pdeathsig: syscall.SIGTERM}
	if err := cmd.Start(); err != nil {
		return nil, err
	}
	server := &Server{Name: name, URL: fmt.Sprintf("http://127.0.0.1:%d", port), Store: store, Log: logPath,
		cmd: cmd, done: make(chan error, 1)}
	go func() { server.done <- cmd.Wait(); logFile.Close() }()
	if err := server.waitReady(90 * time.Second); err != nil {
		server.Stop()
		return nil, fmt.Errorf("%s (%s): %w; log: %s", name, bin, err, logPath)
	}
	return server, nil
}

func (s *Server) waitReady(limit time.Duration) error {
	deadline := time.Now().Add(limit)
	for time.Now().Before(deadline) {
		select {
		case err := <-s.done:
			s.done <- err
			return fmt.Errorf("exited before it was ready: %v", err)
		default:
		}
		response, err := http.Get(s.URL + "/health/live")
		if err == nil {
			response.Body.Close()
			if response.StatusCode < 500 {
				return nil
			}
		}
		time.Sleep(150 * time.Millisecond)
	}
	return errors.New("not ready in time")
}

// Stop ends the server gracefully, then kills it after 15 s.
func (s *Server) Stop() {
	if s.cmd.Process == nil {
		return
	}
	_ = syscall.Kill(-s.cmd.Process.Pid, syscall.SIGTERM)
	select {
	case <-s.done:
	case <-time.After(15 * time.Second):
		_ = syscall.Kill(-s.cmd.Process.Pid, syscall.SIGKILL)
		<-s.done
	}
}

func hostOf(origin string) string {
	parsed, err := url.Parse(origin)
	if err != nil {
		return origin
	}
	return parsed.Host
}
