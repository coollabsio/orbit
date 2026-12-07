package jobs

import (
	"context"
	"errors"
	"fmt"
	"log/slog"
	"time"

	"github.com/coollabsio/orbit/server/internal/platform/db"
)

// JobContext is what a handler gets: the job (with the kind the handler registered) and its claim.
type JobContext struct {
	Job   Job
	Claim Claim
}

// Handler runs one job. Its ctx ends when the worker shuts down; a handler that then returns an error puts the
// job back in the queue without spending the attempt. Return Retryable or Permanent; any other error counts as
// retryable.
type Handler func(ctx context.Context, job JobContext) error

type WorkerConfig struct {
	concurrency       int
	pollInterval      time.Duration
	drainTimeout      time.Duration
	heartbeatInterval time.Duration
}

var ErrZeroConcurrency = errors.New("worker concurrency must be positive")

func NewWorkerConfig(concurrency int) (WorkerConfig, error) {
	if concurrency <= 0 {
		return WorkerConfig{}, ErrZeroConcurrency
	}
	return WorkerConfig{
		concurrency:       concurrency,
		pollInterval:      100 * time.Millisecond,
		drainTimeout:      30 * time.Second,
		heartbeatInterval: DefaultHeartbeat,
	}, nil
}

func DefaultWorkerConfig() WorkerConfig {
	config, _ := NewWorkerConfig(4)
	return config
}

func (c WorkerConfig) WithPollInterval(interval time.Duration) WorkerConfig {
	c.pollInterval = interval
	return c
}

func (c WorkerConfig) WithDrainTimeout(timeout time.Duration) WorkerConfig {
	c.drainTimeout = timeout
	return c
}

func (c WorkerConfig) WithHeartbeatInterval(interval time.Duration) WorkerConfig {
	c.heartbeatInterval = interval
	return c
}

// HandlerPanickedError is what Run returns after a handler panicked; the worker went on running jobs.
type HandlerPanickedError struct{ Kind string }

func (e *HandlerPanickedError) Error() string {
	return fmt.Sprintf("job handler panicked for kind %s", e.Kind)
}

type registeredHandler struct {
	kind JobKind
	run  Handler
}

// Worker claims jobs and runs them with the registered handlers. It keeps one of its slots for critical jobs.
type Worker struct {
	store    *JobStore
	config   WorkerConfig
	handlers map[string]registeredHandler
}

func NewWorker(store *JobStore, config WorkerConfig) *Worker {
	return &Worker{store: store, config: config, handlers: map[string]registeredHandler{}}
}

// WithHandler registers kind's policy in the store and handler for its jobs.
func (w *Worker) WithHandler(kind JobKind, handler Handler) error {
	if err := w.store.RegisterKind(kind); err != nil {
		return err
	}
	w.handlers[kind.name] = registeredHandler{kind: kind, run: handler}
	return nil
}

type taskMetadata struct {
	kind     string
	priority JobPriority
}

type taskDone struct {
	task     int
	err      error
	panicked bool
}

// Run claims and runs jobs until ctx ends, then waits up to the drain timeout for the running jobs and cancels
// the rest. A busy database is retried on the next poll. Run returns the first error of a job's store write or
// the first handler panic once it stops, and a store error of a claim at once.
func (w *Worker) Run(ctx context.Context) error {
	// Store writes of running jobs go on after shutdown (complete, release); abort ends them after the drain.
	taskCtx, abort := context.WithCancel(context.WithoutCancel(ctx))
	defer abort()
	done := make(chan taskDone, w.config.concurrency)
	tasks := map[int]taskMetadata{}
	nextTask := 0
	activeNoncritical := 0
	var firstError error
	handleJoin := func(result taskDone) {
		metadata, ok := tasks[result.task]
		if !ok {
			return
		}
		delete(tasks, result.task)
		if metadata.priority != PriorityCritical {
			activeNoncritical = max(activeNoncritical-1, 0)
		}
		if result.panicked {
			slog.Error("job handler panicked", "job_kind", metadata.kind)
			if firstError == nil {
				firstError = &HandlerPanickedError{Kind: metadata.kind}
			}
		} else if result.err != nil {
			// The job's claim runs out and the job runs again.
			if err := unlessBusy(result.err); err != nil && firstError == nil {
				firstError = err
			}
		}
	}
	// claimAndSpawn claims one job of selection and starts it; true when it claimed one.
	claimAndSpawn := func(selection ClaimSelection) (bool, error) {
		claim, err := w.store.ClaimAtDatabaseTime(ctx, selection)
		if ctx.Err() != nil {
			return false, nil
		}
		if err := unlessBusy(err); err != nil || claim == nil {
			return false, err
		}
		metadata, err := w.spawnClaim(ctx, taskCtx, nextTask, claim, done)
		if ctx.Err() != nil {
			return false, nil
		}
		if err := unlessBusy(err); err != nil {
			return false, err
		}
		if metadata != nil {
			tasks[nextTask] = *metadata
			nextTask++
			if metadata.priority != PriorityCritical {
				activeNoncritical++
			}
		}
		return true, nil
	}

	noncriticalSlots := max(w.config.concurrency-1, 1)
	for {
		for reaped := true; reaped; {
			select {
			case result := <-done:
				handleJoin(result)
			default:
				reaped = false
			}
		}
		if ctx.Err() != nil {
			break
		}

		claimed := false
		if len(tasks) < w.config.concurrency {
			var err error
			if claimed, err = claimAndSpawn(ClaimCritical); err != nil {
				return err
			}
		}
		if ctx.Err() != nil {
			break
		}
		if !claimed && len(tasks) < w.config.concurrency && activeNoncritical < noncriticalSlots {
			var err error
			if claimed, err = claimAndSpawn(ClaimNonCritical); err != nil {
				return err
			}
		}
		if claimed {
			continue
		}
		select {
		case <-ctx.Done():
		case <-time.After(w.config.pollInterval):
		}
	}

	drain := time.NewTimer(w.config.drainTimeout)
	defer drain.Stop()
	for len(tasks) > 0 {
		select {
		case result := <-done:
			handleJoin(result)
		case <-drain.C:
			abort()
			return firstError
		}
	}
	return firstError
}

// spawnClaim starts the job of claim as task; nil metadata when the job row is invalid and was failed instead.
func (w *Worker) spawnClaim(ctx, taskCtx context.Context, task int, claim *Claim,
	done chan<- taskDone) (*taskMetadata, error) {
	job, err := w.store.Get(ctx, claim.JobID)
	var invalid *InvalidDataError
	switch {
	case errors.As(err, &invalid):
		// A row the worker cannot read (payload, state, priority): the job fails, the worker goes on.
		slog.Error("job worker: a job row is invalid; failing it", "job_id", claim.JobID.String(), "error", err)
		now, err2 := w.store.DatabaseNow(ctx)
		if err2 != nil {
			return nil, err2
		}
		_, err2 = w.store.Fail(ctx, claim, &JobError{Permanent: true, Message: "invalid job data: " + err.Error()}, now)
		return nil, err2
	case err != nil:
		return nil, err
	case job == nil:
		return nil, &NotFoundError{ID: claim.JobID}
	}
	handler, registered := w.handlers[job.Kind.name]
	metadata := &taskMetadata{kind: job.Kind.name, priority: job.Priority}
	go func() {
		err, panicked := executeClaim(taskCtx, ctx.Done(), w.store, *job, *claim, handler, registered,
			w.config.heartbeatInterval)
		done <- taskDone{task: task, err: err, panicked: panicked}
	}()
	return metadata, nil
}

// unlessBusy is err, except that a database busy with another writer (db.IsTransientLockError) is logged and
// gives nil: the worker tries again on its next poll instead of stopping.
func unlessBusy(err error) error {
	if err != nil && db.IsTransientLockError(err) {
		slog.Warn("job worker: the database is busy; retrying", "error", err)
		return nil
	}
	return err
}

type handlerResult struct {
	err      error
	panicked bool
}

// executeClaim runs the handler of job, heartbeats its claim, and records the outcome. shutdown closes when the
// worker stops: the handler's context ends then. It returns early, ending the handler's context, when the claim
// is lost.
func executeClaim(ctx context.Context, shutdown <-chan struct{}, store *JobStore, job Job, claim Claim,
	handler registeredHandler, registered bool, heartbeatInterval time.Duration) (error, bool) {
	handlerCtx, cancelHandler := context.WithCancel(ctx)
	defer cancelHandler()
	run := handler.run
	if registered {
		job.Kind = handler.kind
	} else {
		run = func(context.Context, JobContext) error {
			return Permanent("no handler is registered for this job kind")
		}
	}
	result := make(chan handlerResult, 1)
	go func() {
		defer func() {
			if recovered := recover(); recovered != nil {
				slog.Error("job handler panic", "job_kind", job.Kind.name, "panic", fmt.Sprint(recovered))
				result <- handlerResult{panicked: true}
			}
		}()
		result <- handlerResult{err: run(handlerCtx, JobContext{Job: job, Claim: claim})}
	}()
	heartbeat := time.NewTicker(heartbeatInterval)
	defer heartbeat.Stop()
	shuttingDown := false

	for {
		select {
		case outcome := <-result:
			now, err := store.DatabaseNow(ctx)
			if err != nil {
				return err, false
			}
			switch {
			case outcome.panicked:
				// Frees the job's slot now instead of when its lease ends; the worker still sees the panic.
				_, err = store.Fail(ctx, &claim, &JobError{Message: "job handler panicked"}, now)
			case outcome.err == nil:
				_, err = store.Complete(ctx, &claim, now)
			case shuttingDown:
				// Interrupted by shutdown: requeue without spending the attempt.
				_, err = store.Release(ctx, &claim, now)
			default:
				_, err = store.Fail(ctx, &claim, asJobError(outcome.err), now)
			}
			return err, outcome.panicked && err == nil
		case <-heartbeat.C:
			now, err := store.DatabaseNow(ctx)
			if err != nil {
				return err, false
			}
			alive, err := store.Heartbeat(ctx, &claim, now)
			if err != nil {
				// A busy database skips one heartbeat; the lease outlasts several.
				if err := unlessBusy(err); err != nil {
					return err, false
				}
			} else if !alive {
				return nil, false
			}
		case <-shutdown:
			shuttingDown = true
			shutdown = nil
			cancelHandler()
		}
	}
}
