package files

import (
	"context"

	"golang.org/x/sync/semaphore"
)

// writerWeight is the whole lock: Pause takes it all, a mutation takes one unit.
const writerWeight = 1 << 30

// AttachmentMutationCoordinator keeps backups and blob changes apart: a mutation holds the read side,
// a backup the write side. The lock is fair: a waiting Pause stops new mutations from starting.
// It also has the operations lock: one blob operation of this process at a time (uploads, reconcile, the
// retention file purge).
type AttachmentMutationCoordinator struct {
	lock       *semaphore.Weighted
	operations *semaphore.Weighted
}

func NewAttachmentMutationCoordinator() *AttachmentMutationCoordinator {
	return &AttachmentMutationCoordinator{
		lock:       semaphore.NewWeighted(writerWeight),
		operations: semaphore.NewWeighted(1),
	}
}

// Begin starts a mutation of the attachment files. Call release when it is done.
func (c *AttachmentMutationCoordinator) Begin(ctx context.Context) (release func(), err error) {
	if err := c.lock.Acquire(ctx, 1); err != nil {
		return nil, err
	}
	return func() { c.lock.Release(1) }, nil
}

// BeginOperation takes the operation lock before the mutation lock, always in this order, so the two cannot
// deadlock.
func (c *AttachmentMutationCoordinator) BeginOperation(ctx context.Context) (release func(), err error) {
	if err := c.operations.Acquire(ctx, 1); err != nil {
		return nil, err
	}
	mutation, err := c.Begin(ctx)
	if err != nil {
		c.operations.Release(1)
		return nil, err
	}
	return func() {
		mutation()
		c.operations.Release(1)
	}, nil
}

// Pause waits until no mutation runs and keeps new ones out until release: the backup's write side. It returns
// ctx's error when ctx ends first.
func (c *AttachmentMutationCoordinator) Pause(ctx context.Context) (release func(), err error) {
	if err := c.lock.Acquire(ctx, writerWeight); err != nil {
		return nil, err
	}
	return func() { c.lock.Release(writerWeight) }, nil
}
