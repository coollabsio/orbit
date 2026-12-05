package db

// The write locks of a Postgres database, and the monitor that reports who holds them too long.
//
// Two levels: every write transaction takes the global lock, exclusive for a global writer and shared for a
// workspace or jobs writer, which then takes the one lock of its workspace or of the job queue. Always in this
// order, and never two second-level locks, so two writers cannot deadlock on them.

import (
	"context"
	"crypto/sha256"
	"database/sql"
	"encoding/binary"
	"fmt"
	"log/slog"
	"runtime"
	"strings"
	"time"

	"github.com/coollabsio/orbit/server/internal/platform/config"
)

const (
	// Bigint advisory key of the global write lock.
	globalKey int64 = 8_030_594_652_542_121_842
	// First key of the two-int advisory locks of workspaces (the second is hashtext(<id>)). Postgres keeps
	// two-int keys apart from bigint keys, so these never collide with globalKey.
	workspaceNamespace int32 = 0x4F52_4257
	// First key of the two-int advisory lock of the job queue (the second is 0).
	jobsNamespace int32 = 0x4F52_424A
	// A writer waits for a lock at most as long as the pool waits for a connection, then fails with a transient
	// lock timeout (55P03).
	lockTimeout = "SET LOCAL lock_timeout = '30s'"
	// Postgres cuts application_name to this many bytes.
	applicationNameBytes = 63

	monitorSingleton      = "write-lock-monitor"
	monitorPoll           = time.Second
	monitorSingletonRetry = 30 * time.Second
	monitorSlowSecs       = 2.0
)

// WriteScope is what a write transaction may touch, and so which writers it excludes.
type WriteScope struct {
	kind        scopeKind
	workspaceID string
}

type scopeKind int

const (
	scopeGlobal scopeKind = iota
	scopeWorkspace
	scopeJobs
)

// GlobalScope excludes every other writer of the database.
func GlobalScope() WriteScope { return WriteScope{kind: scopeGlobal} }

// WorkspaceScope excludes the writers of this workspace and every global writer.
func WorkspaceScope(workspaceID string) WriteScope {
	return WriteScope{kind: scopeWorkspace, workspaceID: workspaceID}
}

// JobsScope excludes the other writers of the job queue and every global writer.
func JobsScope() WriteScope { return WriteScope{kind: scopeJobs} }

// CallSite is the file and line of the code that began a write transaction.
type CallSite struct {
	File string
	Line int
}

// moduleRoot is the path prefix of this module in runtime.Caller file names (absolute, or the module path with
// -trimpath), so call sites read as server/internal/....
var moduleRoot = func() string {
	_, file, _, _ := runtime.Caller(0)
	return strings.TrimSuffix(file, "server/internal/platform/db/writelock.go")
}()

// callerOf is the call site skip frames above the function that calls callerOf.
func callerOf(skip int) CallSite {
	_, file, line, _ := runtime.Caller(skip + 2)
	return CallSite{File: strings.TrimPrefix(file, moduleRoot), Line: line}
}

// WriteLockSQL is the statements that open a Postgres write transaction: the lock timeout, the call site as
// application_name (for pg_stat_activity and the monitor) and the locks of scope. SET LOCAL ends with the
// transaction.
func WriteLockSQL(scope WriteScope, mode config.WriteLockMode, caller CallSite) string {
	var locks string
	switch {
	case scope.kind == scopeWorkspace && mode == config.WriteLockWorkspace:
		locks = fmt.Sprintf("SELECT 1 FROM pg_advisory_xact_lock_shared(%d); "+
			"SELECT 1 FROM pg_advisory_xact_lock(%d, hashtext('%s'))", globalKey, workspaceNamespace, scope.workspaceID)
	case scope.kind == scopeJobs && mode == config.WriteLockWorkspace:
		locks = fmt.Sprintf("SELECT 1 FROM pg_advisory_xact_lock_shared(%d); "+
			"SELECT 1 FROM pg_advisory_xact_lock(%d, 0)", globalKey, jobsNamespace)
	default:
		locks = fmt.Sprintf("SELECT 1 FROM pg_advisory_xact_lock(%d)", globalKey)
	}
	return fmt.Sprintf("%s; SET LOCAL application_name = '%s'; %s", lockTimeout, callSiteTag(caller), locks)
}

// callSiteTag is orbit:<file>:<line>, safe in a SQL string literal: only [A-Za-z0-9_./:-], and the end of the
// path when the name is too long.
func callSiteTag(caller CallSite) string {
	const prefix = "orbit:"
	line := fmt.Sprintf(":%d", caller.Line)
	var file strings.Builder
	for _, c := range caller.File {
		if c < 128 && (c >= 'a' && c <= 'z' || c >= 'A' && c <= 'Z' || c >= '0' && c <= '9' ||
			strings.ContainsRune("_./:-", c)) {
			file.WriteRune(c)
		}
	}
	name := file.String()
	room := applicationNameBytes - len(prefix) - len(line)
	if len(name) > room {
		name = name[len(name)-room:]
	}
	return prefix + name + line
}

// validWorkspaceID guards the id that WriteLockSQL puts into a string literal: a UUID in its text form.
func validWorkspaceID(id string) bool {
	if len(id) != 36 {
		return false
	}
	for i, c := range []byte(id) {
		if i == 8 || i == 13 || i == 18 || i == 23 {
			if c != '-' {
				return false
			}
		} else if !(c >= '0' && c <= '9' || c >= 'a' && c <= 'f' || c >= 'A' && c <= 'F') {
			return false
		}
	}
	return true
}

// ImmediateTransaction is a write transaction that excludes every other writer of the database, on both
// backends: SQLite takes the write lock with BEGIN IMMEDIATE, Postgres the global advisory lock.
func (d *Database) ImmediateTransaction(ctx context.Context) (*sql.Tx, error) {
	return d.BeginWrite(ctx, GlobalScope(), callerOf(0))
}

// WorkspaceTransaction is a write transaction that excludes the other writers of workspaceID and every
// ImmediateTransaction, but not the writers of other workspaces (on Postgres; a SQLite database has one
// writer). Use it only when the transaction reads and writes rows of this workspace only, plus rows that a
// unique constraint or one atomic statement protects. With ORBIT_WRITE_LOCK=global it is an ImmediateTransaction.
func (d *Database) WorkspaceTransaction(ctx context.Context, workspaceID string) (*sql.Tx, error) {
	return d.BeginWrite(ctx, WorkspaceScope(workspaceID), callerOf(0))
}

// JobsTransaction is a write transaction of the job store: it excludes the other job store writers and every
// ImmediateTransaction, but not the writers of the workspaces. With ORBIT_WRITE_LOCK=global it is an
// ImmediateTransaction.
func (d *Database) JobsTransaction(ctx context.Context) (*sql.Tx, error) {
	return d.BeginWrite(ctx, JobsScope(), callerOf(0))
}

// BeginWrite begins a write transaction of scope; caller names the code for application_name.
func (d *Database) BeginWrite(ctx context.Context, scope WriteScope, caller CallSite) (*sql.Tx, error) {
	if scope.kind == scopeWorkspace && !validWorkspaceID(scope.workspaceID) {
		return nil, fmt.Errorf("invalid workspace id %q for a write transaction", scope.workspaceID)
	}
	if d.backend == Sqlite {
		// SQLite has one writer for the whole file; _txlock=immediate makes this BEGIN IMMEDIATE.
		return d.beginTx(ctx, nil)
	}
	tx, err := d.beginTx(ctx, nil)
	if err != nil {
		return nil, err
	}
	// Built from constants, a checked UUID and a filtered call site only. No arguments: the simple protocol
	// runs all statements.
	if _, err := tx.ExecContext(ctx, WriteLockSQL(scope, d.writeLock, caller)); err != nil {
		tx.Rollback()
		return nil, err
	}
	return tx, nil
}

func singletonKey(name string) int64 {
	digest := sha256.Sum256([]byte("orbit.singleton." + name))
	return int64(binary.BigEndian.Uint64(digest[:8]))
}

// One row per session that holds or waits for a write lock. A bigint advisory key shows in pg_locks as objsubid
// 1 with its high half in classid and its low half in objid; a two-int key as objsubid 2 with the first key in
// classid.
const monitorQuery = `SELECT a.pid, ` +
	`(EXTRACT(EPOCH FROM a.xact_start) * 1000000)::bigint, ` +
	`EXTRACT(EPOCH FROM clock_timestamp() - a.xact_start)::float8, ` +
	`CASE WHEN bool_or(l.granted AND l.objsubid = 2 AND l.classid = $4::bigint::oid) THEN 'jobs' ` +
	`WHEN bool_or(l.granted AND l.objsubid = 2) THEN 'workspace' ` +
	`WHEN bool_or(l.granted AND l.mode = 'ShareLock') THEN 'shared' ` +
	`ELSE 'exclusive' END, ` +
	`bool_or(l.granted), ` +
	`bool_or(NOT l.granted), ` +
	`COALESCE(a.application_name, ''), ` +
	`COALESCE(a.state, ''), ` +
	`COALESCE(left(a.query, 120), '') ` +
	`FROM pg_locks l ` +
	`JOIN pg_stat_activity a ON a.pid = l.pid ` +
	`WHERE l.locktype = 'advisory' ` +
	`AND l.database = (SELECT oid FROM pg_database WHERE datname = current_database()) ` +
	`AND ((l.objsubid = 1 AND l.classid = $1::bigint::oid AND l.objid = $2::bigint::oid) ` +
	`OR (l.objsubid = 2 AND l.classid IN ($3::bigint::oid, $4::bigint::oid))) ` +
	`AND a.xact_start IS NOT NULL ` +
	`GROUP BY a.pid, a.xact_start, a.application_name, a.state, a.query`

// RunWriteLockMonitor logs each write transaction that holds a write lock for more than two seconds, once, and
// its duration when it ends. One server of the cluster runs it; it ends with ctx and never fails: an error is
// logged and the monitor starts again.
func RunWriteLockMonitor(ctx context.Context, d *Database) {
	if d.backend != Postgres {
		<-ctx.Done()
		return
	}
	for {
		singleton, err := d.TrySingleton(ctx, monitorSingleton)
		if err == nil && singleton != nil {
			err = watchWriteLocks(ctx, singleton)
			singleton.Release()
		}
		if ctx.Err() != nil {
			return
		}
		if err != nil {
			slog.Warn("write lock monitor stopped; it will start again", "error", err)
		}
		select {
		case <-ctx.Done():
			return
		case <-time.After(monitorSingletonRetry):
		}
	}
}

type reportedTransaction struct {
	applicationName string
	mode            string
	heldSecs        float64
}

// watchWriteLocks polls on the singleton's own connection: when that connection is lost, so is the singleton,
// and the poll fails instead of running next to another server's monitor.
func watchWriteLocks(ctx context.Context, singleton *Singleton) error {
	conn := singleton.conn
	if _, err := conn.ExecContext(ctx, "SET application_name = 'orbit:write-lock-monitor'"); err != nil {
		return err
	}
	type key struct {
		pid     int32
		started int64
	}
	reported := map[key]*reportedTransaction{}
	for {
		rows, err := conn.QueryContext(ctx, monitorQuery, globalKey>>32, globalKey&0xFFFF_FFFF,
			int64(workspaceNamespace), int64(jobsNamespace))
		if err != nil {
			return err
		}
		type row struct {
			pid                          int32
			started                      int64
			heldSecs                     float64
			mode                         string
			holds, waits                 bool
			applicationName, state, text string
		}
		var all []row
		for rows.Next() {
			var r row
			if err := rows.Scan(&r.pid, &r.started, &r.heldSecs, &r.mode, &r.holds, &r.waits,
				&r.applicationName, &r.state, &r.text); err != nil {
				rows.Close()
				return err
			}
			all = append(all, r)
		}
		if err := rows.Err(); err != nil {
			return err
		}
		waiters := 0
		for _, r := range all {
			if r.waits {
				waiters++
			}
		}
		holders := map[key]bool{}
		for _, r := range all {
			if !r.holds {
				continue
			}
			k := key{r.pid, r.started}
			holders[k] = true
			if known, ok := reported[k]; ok {
				known.heldSecs = r.heldSecs
			} else if r.heldSecs >= monitorSlowSecs {
				slog.Warn("slow write transaction holds a write lock", "application_name", r.applicationName,
					"held_secs", r.heldSecs, "mode", r.mode, "waiters", waiters, "state", r.state, "query", r.text,
					"pid", r.pid)
				reported[k] = &reportedTransaction{applicationName: r.applicationName, mode: r.mode, heldSecs: r.heldSecs}
			}
		}
		for k, known := range reported {
			if !holders[k] {
				slog.Warn("slow write transaction ended", "application_name", known.applicationName,
					"held_secs", known.heldSecs, "mode", known.mode, "pid", k.pid)
				delete(reported, k)
			}
		}
		select {
		case <-ctx.Done():
			return nil
		case <-time.After(monitorPoll):
		}
	}
}
