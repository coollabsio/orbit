package tasks

import (
	"context"
	"crypto/sha256"
	"database/sql"
	"encoding/binary"
	"fmt"
	"slices"

	"github.com/coollabsio/orbit/server/internal/audit"
	"github.com/coollabsio/orbit/server/internal/platform/db"
	"github.com/coollabsio/orbit/server/internal/platform/id"
	"github.com/coollabsio/orbit/server/internal/platform/jsonx"
	"github.com/coollabsio/orbit/server/internal/platform/timestamp"
)

// Store is the tasks repository (TaskRepository). The With* options return a changed copy, for the token API
// (project grant, token attribution, revisions) and the importers.
type Store struct {
	db *db.Database
	// grant is the projects an API token was granted; nil without a token grant (an empty grant reaches no
	// project).
	grant       *[]id.ID
	token       *TokenActor
	integration *ServiceAccount
	// revisions: expected_version of task updates and deletes is the task's Revision.
	revisions bool
	// importing: writes notify nobody and run no sub-issue automation (tasks:import token).
	importing bool
}

// TokenActor is the API token behind a write, for its audit rows: the token, and the service account it acts as
// (nil for a member's own token).
type TokenActor struct {
	TokenID        id.ID
	ServiceAccount *ServiceAccount
}

type ServiceAccount struct {
	ID   id.ID
	Name string
}

func NewStore(database *db.Database) *Store { return &Store{db: database} }

func (s *Store) Database() *db.Database { return s.db }

// WithProjectGrant limits the store to the projects an API token was granted (with_project_grant).
func (s *Store) WithProjectGrant(projects []id.ID) *Store {
	c := *s
	granted := slices.Clone(projects)
	if granted == nil {
		granted = []id.ID{}
	}
	c.grant = &granted
	return &c
}

// WithToken attributes writes to an API token (with_token).
func (s *Store) WithToken(token TokenActor) *Store {
	c := *s
	c.token = &token
	return &c
}

// WithRevisions makes updates and deletes check the task's Revision instead of its version, so they also
// conflict with co-edits of the description made after the caller's read (the token API).
func (s *Store) WithRevisions() *Store {
	c := *s
	c.revisions = true
	return &c
}

// WithImport makes writes copy another tool's state: no notifications, no sub-issue automation.
func (s *Store) WithImport() *Store {
	c := *s
	c.importing = true
	return &c
}

// expectedVersion is the task's version when expected proves that the caller saw current: expected is the
// version, or with WithRevisions the revision. The conflict names the value the caller sends next.
func (s *Store) expectedVersion(expected uint64, current TaskRecord) (uint64, error) {
	if !s.revisions {
		if err := checkVersion(expected, current.Version, current); err != nil {
			return 0, err
		}
		return current.Version, nil
	}
	revision := Revision(current.Version, current.UpdatedAt)
	if expected != revision {
		record, err := toJSONObject(current)
		if err != nil {
			return 0, ErrConflict
		}
		record["version"] = revision
		return 0, &VersionConflictError{Current: record}
	}
	return current.Version, nil
}

// notifies: whether the write notifies members. A service account's write does not (a notification names a
// member as the actor), and an import does not either.
func (s *Store) notifies() bool { return !s.importing && s.serviceAccount() == nil }

func (s *Store) serviceAccount() *ServiceAccount {
	if s.token == nil {
		return s.integration
	}
	return s.token.ServiceAccount
}

// attribution is the audit actor and metadata of a write: the person, or for a service account's token none, with
// the token and service account named in the metadata. metadata is copied, never changed.
func (s *Store) attribution(actorID id.ID, metadata map[string]any) (*id.ID, map[string]any) {
	if s.integration != nil {
		metadata["actor_service_account_id"] = s.integration.ID
		metadata["actor_service_account_name"] = s.integration.Name
		return nil, metadata
	}
	if s.token == nil {
		return &actorID, metadata
	}
	attributed := make(map[string]any, len(metadata)+3)
	for key, value := range metadata {
		attributed[key] = value
	}
	attributed["api_token_id"] = s.token.TokenID
	if account := s.token.ServiceAccount; account != nil {
		attributed["actor_service_account_id"] = account.ID
		attributed["actor_service_account_name"] = account.Name
		return nil, attributed
	}
	return &actorID, attributed
}

// recordWrite writes the success audit row of a write with its attribution (record_write). metadata nil is {}.
func (s *Store) recordWrite(ctx context.Context, tx *sql.Tx, workspaceID, actorID id.ID, action, resourceType string,
	resourceID id.ID, requestID string, metadata map[string]any, now timestamp.Millis) error {
	if metadata == nil {
		metadata = map[string]any{}
	}
	actor, metadata := s.attribution(actorID, metadata)
	return audit.Record(ctx, tx, workspaceID, audit.Entry{ActorID: actor, Action: action, Outcome: audit.Success,
		ResourceType: resourceType, ResourceID: &resourceID, RequestID: requestID, Metadata: metadata, Now: now, Importing: s.importing})
}

// grantedProjects is the projects an API token was granted; ok is false without a token grant.
func (s *Store) grantedProjects() (projects []id.ID, ok bool) {
	if s.grant == nil {
		return nil, false
	}
	return *s.grant, true
}

// requireGrantedProject: an API token reads only the projects it was granted (ErrNotFound otherwise).
func (s *Store) requireGrantedProject(projectID id.ID) error {
	if s.grant != nil && !slices.Contains(*s.grant, projectID) {
		return ErrNotFound
	}
	return nil
}

// checkTargetGrant: a project move (target, nil when the project does not change) must land in one of the token's
// projects too (check_target_grant).
func (s *Store) checkTargetGrant(target *id.ID) error {
	if s.grant != nil && target != nil && !slices.Contains(*s.grant, *target) {
		return ErrNotFound
	}
	return nil
}

// checkProjectGrant: with a token grant, every project of the task's whole sub-issue tree (parents and children,
// transitively) must be granted, else ErrNotFound (check_project_grant).
func (s *Store) checkProjectGrant(ctx context.Context, tx *sql.Tx, workspaceID, taskID id.ID) error {
	if s.grant == nil {
		return nil
	}
	projects, err := queryIDs(ctx, tx, "WITH RECURSIVE edges(a, b) AS (SELECT id, parent_task_id FROM tasks "+
		"WHERE workspace_id = $2 AND parent_task_id IS NOT NULL UNION SELECT parent_task_id, id FROM tasks "+
		"WHERE workspace_id = $2 AND parent_task_id IS NOT NULL), related(id) AS (SELECT id FROM tasks "+
		"WHERE id = $1 AND workspace_id = $2 UNION SELECT e.b FROM edges e JOIN related r ON e.a = r.id) "+
		"SELECT DISTINCT project_id FROM tasks WHERE id IN (SELECT id FROM related)", taskID, workspaceID)
	if err != nil {
		return err
	}
	if len(projects) == 0 {
		return ErrNotFound
	}
	for _, project := range projects {
		if !slices.Contains(*s.grant, project) {
			return ErrNotFound
		}
	}
	return nil
}

// checkVersion is check_version: a stale expected version is a *VersionConflictError with the current record.
func checkVersion(expected, current uint64, record any) error {
	if expected == current {
		return nil
	}
	return &VersionConflictError{Current: record}
}

// Revision is what a write must match to show that its caller saw the current task, version
// and updated_at together (co-edits move updated_at without a version bump). Below 2^53.
func Revision(version uint64, updatedAt timestamp.Millis) uint64 {
	digest := sha256.Sum256([]byte(fmt.Sprintf("%d:%d", version, updatedAt.Int64())))
	return binary.BigEndian.Uint64(digest[:8]) >> 11
}

// toJSONObject is a record as a JSON object.
func toJSONObject(record any) (map[string]any, error) {
	encoded, err := jsonx.Marshal(record)
	if err != nil {
		return nil, err
	}
	var object map[string]any
	if err := jsonx.Decode(encoded, &object); err != nil {
		return nil, err
	}
	return object, nil
}
