// Package jobs is Orbit's durable job queue: the job store on the jobs table, the
// worker that runs claimed jobs, and the scheduler that turns recurring schedules into jobs.
package jobs

import (
	"bytes"
	"encoding/json"
	"errors"
	"fmt"
	"slices"
	"sync"
	"time"

	"github.com/coollabsio/orbit/server/internal/platform/id"
	"github.com/coollabsio/orbit/server/internal/platform/timestamp"
)

// JobKindRegistry holds the policy of each job kind by name; a kind that is not registered resolves to the
// default policy.
type JobKindRegistry struct {
	mu    sync.RWMutex
	kinds map[string]JobKind
}

func NewJobKindRegistry() *JobKindRegistry {
	return &JobKindRegistry{kinds: map[string]JobKind{}}
}

// Register adds kind; registering the same policy again is a no-op, a different policy under the same name fails.
func (r *JobKindRegistry) Register(kind JobKind) error {
	r.mu.Lock()
	defer r.mu.Unlock()
	if existing, ok := r.kinds[kind.name]; ok {
		if existing.equal(kind) {
			return nil
		}
		return &JobKindRegistrationError{Name: kind.name}
	}
	r.kinds[kind.name] = kind
	return nil
}

func (r *JobKindRegistry) Resolve(name string) JobKind {
	r.mu.RLock()
	defer r.mu.RUnlock()
	if kind, ok := r.kinds[name]; ok {
		return kind
	}
	return NewJobKind(name)
}

type JobKindRegistrationError struct{ Name string }

func (e *JobKindRegistrationError) Error() string {
	return fmt.Sprintf("job kind %s is already registered with a different policy", e.Name)
}

const (
	DefaultMaxAttempts = 8
	DefaultLease       = 5 * time.Minute
	DefaultHeartbeat   = 30 * time.Second
)

// DefaultRetryDelays is the wait before attempt 2, 3, … 8.
var DefaultRetryDelays = []time.Duration{
	10 * time.Second,
	30 * time.Second,
	2 * time.Minute,
	10 * time.Minute,
	time.Hour,
	6 * time.Hour,
	24 * time.Hour,
}

// JobLimits is how many jobs of one kind may run at once. Nil is no limit.
type JobLimits struct {
	// On all servers of the database together.
	Concurrency *uint32
	// For one workspace, while another workspace has a job of the kind waiting.
	WorkspaceConcurrency *uint32
}

func (l JobLimits) equal(other JobLimits) bool {
	same := func(a, b *uint32) bool { return a == nil && b == nil || a != nil && b != nil && *a == *b }
	return same(l.Concurrency, other.Concurrency) && same(l.WorkspaceConcurrency, other.WorkspaceConcurrency)
}

// JobKind is the name and the policy of a kind of job. The With… methods return a changed copy.
type JobKind struct {
	name            string
	sensitiveFields map[string]bool
	maxAttempts     uint32
	retryDelays     []time.Duration
	lease           time.Duration
	limits          JobLimits
}

func NewJobKind(name string) JobKind {
	return JobKind{
		name:        name,
		maxAttempts: DefaultMaxAttempts,
		retryDelays: DefaultRetryDelays,
		lease:       DefaultLease,
	}
}

func (k JobKind) Name() string { return k.name }

func (k JobKind) WithSensitiveFields(fields ...string) JobKind {
	k.sensitiveFields = map[string]bool{}
	for _, field := range fields {
		k.sensitiveFields[field] = true
	}
	return k
}

func (k JobKind) WithRetryPolicy(maxAttempts uint32, delays []time.Duration) JobKind {
	if maxAttempts == 0 {
		panic("job kinds require at least one attempt")
	}
	k.maxAttempts = maxAttempts
	k.retryDelays = slices.Clone(delays)
	return k
}

func (k JobKind) WithLease(lease time.Duration) JobKind {
	if lease == 0 {
		panic("job leases cannot be disabled")
	}
	k.lease = lease
	return k
}

func (k JobKind) WithConcurrencyLimit(limit uint32) JobKind {
	if limit == 0 {
		panic("job kind concurrency must be positive")
	}
	k.limits.Concurrency = &limit
	return k
}

func (k JobKind) WithWorkspaceLimit(limit uint32) JobKind {
	if limit == 0 {
		panic("job kind workspace concurrency must be positive")
	}
	k.limits.WorkspaceConcurrency = &limit
	return k
}

// DefaultLimits is the limits in code; a job_limits row replaces them.
func (k JobKind) DefaultLimits() JobLimits { return k.limits }

func (k JobKind) MaxAttempts() uint32 { return k.maxAttempts }

func (k JobKind) Lease() time.Duration { return k.lease }

// retryDelay is the wait after failedAttempt (1-based), or false when the policy has none.
func (k JobKind) retryDelay(failedAttempt uint32) (time.Duration, bool) {
	index := int(max(failedAttempt, 1) - 1)
	if index >= len(k.retryDelays) {
		return 0, false
	}
	return k.retryDelays[index], true
}

func (k JobKind) equal(other JobKind) bool {
	if len(k.sensitiveFields) != len(other.sensitiveFields) {
		return false
	}
	for field := range k.sensitiveFields {
		if !other.sensitiveFields[field] {
			return false
		}
	}
	return k.name == other.name && k.maxAttempts == other.maxAttempts &&
		slices.Equal(k.retryDelays, other.retryDelays) && k.lease == other.lease && k.limits.equal(other.limits)
}

// RedactPayload is payload with the value of every sensitive field, at any depth, replaced by "[REDACTED]".
// A payload that is not JSON is returned as is.
func (k JobKind) RedactPayload(payload json.RawMessage) json.RawMessage {
	var value any
	decoder := json.NewDecoder(bytes.NewReader(payload))
	decoder.UseNumber()
	if err := decoder.Decode(&value); err != nil {
		return payload
	}
	var redact func(any)
	redact = func(value any) {
		switch value := value.(type) {
		case map[string]any:
			for name, inner := range value {
				if k.sensitiveFields[name] {
					value[name] = "[REDACTED]"
				} else {
					redact(inner)
				}
			}
		case []any:
			for _, inner := range value {
				redact(inner)
			}
		}
	}
	redact(value)
	redacted, err := json.Marshal(value)
	if err != nil {
		return payload
	}
	return redacted
}

type JobPriority string

const (
	PriorityLow      JobPriority = "low"
	PriorityNormal   JobPriority = "normal"
	PriorityHigh     JobPriority = "high"
	PriorityCritical JobPriority = "critical"
)

func parsePriority(value string) (JobPriority, error) {
	switch priority := JobPriority(value); priority {
	case PriorityLow, PriorityNormal, PriorityHigh, PriorityCritical:
		return priority, nil
	}
	return "", invalidData("unknown job priority " + value)
}

type JobState string

const (
	StateQueued    JobState = "queued"
	StateRunning   JobState = "running"
	StateSucceeded JobState = "succeeded"
	StateFailed    JobState = "failed"
	StateDead      JobState = "dead"
)

func parseState(value string) (JobState, error) {
	switch state := JobState(value); state {
	case StateQueued, StateRunning, StateSucceeded, StateFailed, StateDead:
		return state, nil
	}
	return "", invalidData("unknown job state " + value)
}

// Job is one row of the jobs table. Payload is the JSON of payload_json. Use DiagnosticPayload in logs.
type Job struct {
	ID            id.ID
	WorkspaceID   *string
	ScheduleID    *id.ID
	ScheduledFor  *timestamp.Millis
	ManualRetryOf *id.ID
	Kind          JobKind
	Payload       json.RawMessage
	State         JobState
	Priority      JobPriority
	AttemptCount  uint32
	MaxAttempts   uint32
	AvailableAt   timestamp.Millis
	CreatedAt     timestamp.Millis
	UpdatedAt     timestamp.Millis
}

// NewJob is a queued job of kind with a new id, available at availableAt.
func NewJob(kind JobKind, payload json.RawMessage, availableAt timestamp.Millis) Job {
	return Job{
		ID:          id.New(),
		Kind:        kind,
		Payload:     payload,
		State:       StateQueued,
		Priority:    PriorityNormal,
		MaxAttempts: kind.maxAttempts,
		AvailableAt: availableAt,
		CreatedAt:   availableAt,
		UpdatedAt:   availableAt,
	}
}

func (j Job) WithPriority(priority JobPriority) Job {
	j.Priority = priority
	return j
}

func (j Job) WithWorkspace(workspaceID string) Job {
	j.WorkspaceID = &workspaceID
	return j
}

func (j Job) DiagnosticPayload() json.RawMessage { return j.Kind.RedactPayload(j.Payload) }

// String never shows the payload.
func (j Job) String() string {
	return fmt.Sprintf("Job{id: %s, kind: %s, payload: [REDACTED], state: %s, priority: %s, attempt: %d/%d}",
		j.ID, j.Kind.name, j.State, j.Priority, j.AttemptCount, j.MaxAttempts)
}

// JobError is the error a handler returns: a retryable one runs the job again after the kind's retry delay
// while attempts are left, a permanent one makes the job dead. A handler error that is not a *JobError counts
// as retryable.
type JobError struct {
	Permanent bool
	Message   string
}

func (e *JobError) Error() string { return e.Message }

func Retryable(message string) error { return &JobError{Message: message} }

func Permanent(message string) error { return &JobError{Permanent: true, Message: message} }

func asJobError(err error) *JobError {
	var jobError *JobError
	if errors.As(err, &jobError) {
		return jobError
	}
	return &JobError{Message: err.Error()}
}
