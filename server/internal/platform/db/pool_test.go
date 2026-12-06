package db

import (
	"context"
	"path/filepath"
	"testing"
	"time"
)

func TestATransactionGivesUpWaitingForABusyPool(t *testing.T) {
	poolTimeout = 200 * time.Millisecond
	t.Cleanup(func() { poolTimeout = PoolTimeout })
	c := NewConfig(filepath.Join(t.TempDir(), "orbit.sqlite"))
	c.MaxConnections = 1
	database, err := Open(context.Background(), c)
	if err != nil {
		t.Fatal(err)
	}
	defer database.Close()
	held, err := database.ImmediateTransaction(context.Background())
	if err != nil {
		t.Fatal(err)
	}
	started := time.Now()
	_, err = database.ImmediateTransaction(context.Background())
	if !IsTransientLockError(err) || time.Since(started) > 5*time.Second {
		t.Fatalf("second transaction: %v after %v", err, time.Since(started))
	}
	// The connection goes back to the pool when the first transaction ends.
	held.Rollback()
	next, err := database.ImmediateTransaction(context.Background())
	if err != nil {
		t.Fatalf("after the first ended: %v", err)
	}
	next.Rollback()
}
