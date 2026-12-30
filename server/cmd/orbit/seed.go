package main

import (
	"context"
	"database/sql"
	"errors"
	"fmt"

	"github.com/coollabsio/orbit/server/internal/chat"
	"github.com/coollabsio/orbit/server/internal/github"
	"github.com/coollabsio/orbit/server/internal/identity"
	"github.com/coollabsio/orbit/server/internal/mailintake"
	"github.com/coollabsio/orbit/server/internal/mailstore"
	"github.com/coollabsio/orbit/server/internal/platform/config"
	"github.com/coollabsio/orbit/server/internal/platform/db"
	"github.com/coollabsio/orbit/server/internal/platform/files"
	"github.com/coollabsio/orbit/server/internal/platform/id"
	"github.com/coollabsio/orbit/server/internal/platform/timestamp"
	"github.com/coollabsio/orbit/server/internal/tasks"
	"github.com/coollabsio/orbit/server/internal/teamspaces"
	"github.com/coollabsio/orbit/server/internal/workspaces"
)

// The development seed: two users, a workspace with a task, chat, mail
// and the GitHub demo. Safe to run again: it adds what is missing.

const (
	seedEmail       = "test@example.com"
	seedMemberEmail = "member@example.com"
	// The hash of "password".
	seedPasswordHash = "$argon2id$v=19$m=19456,t=2,p=1$WUH9bzy7j6QyIqQ+iO+WUA$E+J7gy74Md7ZnwnccCH7oMqGdoj/u2SDc5QLvOzKMpA"
	seedRequestID    = "development-seed"
	// Mailpit's SMTP port as AGENTS.md starts it.
	devSMTPHost = "127.0.0.1"
	devSMTPPort = int64(11025)
)

// defaultStatuses are the task statuses of a new workspace: name, color, category.
var defaultStatuses = [...][3]string{
	{"Backlog", "#8b8f98", "unstarted"},
	{"Todo", "#8b8f98", "unstarted"},
	{"In Progress", "#f2c94c", "started"},
	{"Done", "#4cb782", "completed"},
	{"Cancelled", "#8b8f98", "cancelled"},
	{"Duplicate", "#8b8f98", "duplicate"},
}

func installSeedData(ctx context.Context, database *db.Database, cfg config.Config) (string, error) {
	people := identity.NewStore(database)
	now := timestamp.Now()
	developer, err := people.FindByEmail(ctx, seedEmail)
	if err != nil {
		return "", err
	}
	var userID, workspaceID, projectID id.ID
	setUp := false
	if developer == nil {
		complete, err := people.SetupComplete(ctx)
		if err != nil {
			return "", err
		}
		if !complete {
			if userID, workspaceID, projectID, err = completeSetup(ctx, people, now); err != nil {
				return "", err
			}
			setUp = true
		}
	}
	if !setUp {
		if developer != nil {
			userID = developer.ID
		} else {
			userID = id.New()
			if err := insertSeedUser(ctx, database, userID, seedEmail, "Orbit Developer", 1, now); err != nil {
				return "", err
			}
		}
		var workspace sql.NullString
		err := database.Pool().QueryRowContext(ctx, "SELECT workspace_id FROM memberships WHERE user_id = $1 AND "+
			"role <> 'guest' ORDER BY created_at LIMIT 1", userID).Scan(&workspace)
		switch {
		case errors.Is(err, sql.ErrNoRows):
			created, err := workspaces.NewStore(database, false).Create(ctx, userID, "Orbit Development", seedRequestID, now)
			if err != nil {
				return "", err
			}
			workspaceID = created.ID
		case err != nil:
			return "", err
		default:
			if workspaceID, err = id.Parse(workspace.String); err != nil {
				return "", err
			}
		}
		if err := database.Pool().QueryRowContext(ctx, "SELECT id FROM projects WHERE workspace_id = $1 ORDER BY "+
			"created_at LIMIT 1", workspaceID).Scan(&projectID); err != nil {
			return "", err
		}
	}
	member, err := people.FindByEmail(ctx, seedMemberEmail)
	if err != nil {
		return "", err
	}
	var memberID id.ID
	if member != nil {
		memberID = member.ID
	} else {
		memberID = id.New()
		if err := insertSeedUser(ctx, database, memberID, seedMemberEmail, "Orbit Member", 0, now); err != nil {
			return "", err
		}
	}
	if _, err := database.Pool().ExecContext(ctx, "INSERT INTO memberships (id, workspace_id, user_id, role, "+
		"created_at, updated_at) VALUES ($1, $2, $3, 'member', $4, $5) ON CONFLICT DO NOTHING",
		id.New(), workspaceID, memberID, now, now); err != nil {
		return "", err
	}
	if err := chat.JoinPublicChannels(ctx, database.Pool(), workspaceID, memberID, now); err != nil {
		return "", err
	}
	var alreadySeeded int64
	if err := database.Pool().QueryRowContext(ctx, "SELECT COUNT(*) FROM tasks JOIN audit_events ON "+
		"audit_events.resource_id = tasks.id WHERE tasks.workspace_id = $1 AND audit_events.action = 'task.created' "+
		"AND audit_events.resource_type = 'task' AND audit_events.request_id = 'development-seed'",
		workspaceID).Scan(&alreadySeeded); err != nil {
		return "", err
	}
	if err := seedChat(ctx, database, workspaceID, userID, memberID); err != nil {
		return "", err
	}
	// Calls are off on a new server. The first seed turns them on; later runs keep a choice made in Admin → Calls.
	if alreadySeeded == 0 {
		if _, err := database.Pool().ExecContext(ctx, "UPDATE instance_settings SET calls_enabled = 1, updated_at = $1 "+
			"WHERE id = 1", now); err != nil {
			return "", err
		}
	}
	if cfg.AppKey != nil {
		uploads := files.NewUploadService(database, files.NewLocalBlobStore(cfg.Data.Attachments),
			files.NewAttachmentMutationCoordinator(), files.DefaultUploadLimits())
		store := mailstore.NewStore(database, uploads, *cfg.AppKey)
		if err := mailintake.SeedMail(ctx, database, store, workspaceID, userID, memberID); err != nil {
			return "", fmt.Errorf("mail seed: %w", err)
		}
	}
	// Development mail goes to the local Mailpit (AGENTS.md), unless a mail server is set already.
	if _, err := database.Pool().ExecContext(ctx, "UPDATE instance_settings SET smtp_host = $1, smtp_port = $2, "+
		"smtp_security = 'none', smtp_from_address = $3, updated_at = $4 WHERE id = 1 AND smtp_host IS NULL",
		devSMTPHost, devSMTPPort, "orbit@orbit.local", now); err != nil {
		return "", err
	}
	// Development is open for sign-up, so new accounts can be tried without an invitation. Every seed run opens it
	// again.
	if _, err := database.Pool().ExecContext(ctx, "UPDATE instance_settings SET registration_open = 1, updated_at = $1 "+
		"WHERE id = 1 AND registration_open = 0", now); err != nil {
		return "", err
	}
	if alreadySeeded == 0 {
		var statusID id.ID
		if err := database.Pool().QueryRowContext(ctx, "SELECT id FROM task_statuses WHERE project_id = $1 ORDER BY "+
			"position LIMIT 1", projectID).Scan(&statusID); err != nil {
			return "", err
		}
		store := tasks.NewStore(database)
		if err := store.TurnOnTimeTracking(ctx, workspaceID, projectID, userID, seedRequestID, now); err != nil {
			return "", err
		}
		if _, err := store.CreateTask(ctx, workspaceID, userID, tasks.CreateTask{
			ProjectID:   projectID,
			StatusID:    statusID,
			Title:       "Review the Orbit foundation",
			Description: "A safe, idempotent development seed record.",
			Priority:    "medium",
			AssigneeIDs: []id.ID{userID},
			LabelIDs:    []id.ID{},
		}, seedRequestID, now); err != nil {
			return "", err
		}
	}
	output := "development seed data installed\nusers: test@example.com, member@example.com\npassword: password\n" +
		"registration: open\nmail: Mailpit at 127.0.0.1:11025 unless a mail server is set"
	if cfg.AppKey != nil {
		output += fmt.Sprintf("\nmailboxes: dev@, member@ and support@%s (sample mail in each)", mailintake.SeedDomain)
	} else {
		output += "\nmailboxes: skipped, they need ORBIT_APP_KEY"
	}
	if github.DemoEnabled() {
		if cfg.AppKey == nil {
			output += "\ngithub: demo skipped, it needs ORBIT_APP_KEY"
		} else {
			seeded, err := github.SeedDemo(ctx, database, *cfg.AppKey, workspaceID, projectID, userID, memberID)
			if err != nil {
				return "", err
			}
			if seeded {
				output += "\ngithub: demo pull requests on acme/orbit (both users connected)"
			} else {
				output += "\ngithub: demo skipped, the workspace has another GitHub App"
			}
		}
	}
	return output, nil
}

func insertSeedUser(ctx context.Context, database *db.Database, userID id.ID, email, name string, admin int64,
	now timestamp.Millis) error {
	_, err := database.Pool().ExecContext(ctx, "INSERT INTO users (id, email, normalized_email, display_name, "+
		"password_hash, installation_admin, created_at, updated_at) VALUES ($1, $2, $3, $4, $5, $6, $7, $8)",
		userID, email, email, name, seedPasswordHash, admin, now, now)
	return err
}

// completeSetup is the seed's complete_setup: the developer becomes the root user with the workspace "Orbit
// Development" and its project "Foundation" (WorkspaceDefaults, insert_first_workspace).
func completeSetup(ctx context.Context, people *identity.Store, now timestamp.Millis) (id.ID, id.ID, id.ID, error) {
	token, err := people.InitializeSetupToken(ctx, now)
	if err != nil {
		return id.ID{}, id.ID{}, id.ID{}, err
	}
	if token == "" {
		if token, _, err = people.RotateSetupToken(ctx, now); err != nil {
			return id.ID{}, id.ID{}, id.ID{}, err
		}
	}
	// complete_setup makes the ids in this order: the user, then WorkspaceDefaults.
	userID := id.New()
	workspaceID, ownerID, projectID := id.New(), id.New(), id.New()
	statusIDs := make([]id.ID, len(defaultStatuses))
	for i := range statusIDs {
		statusIDs[i] = id.New()
	}
	firstWorkspace := func(ctx context.Context, tx *sql.Tx) error {
		// Created at setup, so it is the root user's first workspace: exempt from billing, unless an older
		// installation already marked one.
		if _, err := tx.ExecContext(ctx, "INSERT INTO workspaces (id, name, version, owner_membership_id, created_at, "+
			"updated_at, billing_exempt, trial_started_at) VALUES ($1, $2, $3, $4, $5, $6, CASE WHEN EXISTS (SELECT 1 "+
			"FROM workspaces WHERE billing_exempt = 1) THEN 0 ELSE 1 END, $5)",
			workspaceID, "Orbit Development", int64(0), ownerID, now, now); err != nil {
			return err
		}
		if _, err := tx.ExecContext(ctx, "INSERT INTO memberships (id, workspace_id, user_id, role, version, created_at, "+
			"updated_at) VALUES ($1, $2, $3, 'owner', $4, $5, $6)", ownerID, workspaceID, userID, int64(0), now, now); err != nil {
			return err
		}
		if err := chat.JoinPublicChannels(ctx, tx, workspaceID, userID, now); err != nil {
			return err
		}
		if _, err := tx.ExecContext(ctx, "INSERT INTO projects (id, workspace_id, name, project_key, color, version, "+
			"created_at, updated_at) VALUES ($1, $2, $3, $4, $5, $6, $7, $8)",
			projectID, workspaceID, "Foundation", "GEN", "#5e6ad2", int64(0), now, now); err != nil {
			return err
		}
		for position, status := range defaultStatuses {
			if _, err := tx.ExecContext(ctx, "INSERT INTO task_statuses (id, workspace_id, project_id, name, "+
				"description, color, category, position, version, created_at, updated_at) VALUES ($1, $2, $3, $4, $5, "+
				"$6, $7, $8, $9, $10, $11)", statusIDs[position], workspaceID, projectID, status[0], "", status[1],
				status[2], int64(position), int64(0), now, now); err != nil {
				return err
			}
		}
		return teamspaces.InsertDefault(ctx, tx, workspaceID, userID, now)
	}
	err = people.CompleteSetup(ctx, identity.RootAccountRequest{Token: token, Email: seedEmail,
		DisplayName: "Orbit Developer", PasswordHash: seedPasswordHash}, userID, firstWorkspace, now)
	return userID, workspaceID, projectID, err
}

// seedChat is seed_chat: a few channels and messages, so chat is not empty in development: a category, a thread, a
// mention that is unread for the developer, a private channel and a direct message. Does nothing once the default
// channel has a message.
func seedChat(ctx context.Context, database *db.Database, workspaceID, developer, member id.ID) error {
	var general id.ID
	err := database.Pool().QueryRowContext(ctx, "SELECT id FROM chat_conversations WHERE workspace_id = $1 AND "+
		"is_default = 1 AND message_count = 0", workspaceID).Scan(&general)
	if errors.Is(err, sql.ErrNoRows) {
		return nil
	}
	if err != nil {
		return err
	}
	store := chat.NewStore(database)
	sent := 0
	send := func(author, conversation id.ID, thread *id.ID, body string) (id.ID, error) {
		sent++
		written, err := store.SendMessage(ctx, workspaceID, author, chat.SendInput{ConversationID: conversation,
			ThreadRootID: thread, Body: body, FileIDs: []id.ID{}, Online: []id.ID{},
			Nonce: fmt.Sprintf("development-seed-%d", sent)})
		if err != nil {
			return id.ID{}, err
		}
		return written.Value.ID, nil
	}
	channel := func(name, topic string, kind chat.ConversationKind, category *id.ID, members []id.ID) (id.ID, error) {
		written, err := store.CreateChannel(ctx, workspaceID, developer, chat.ChannelCreate{Name: name, Topic: topic,
			CategoryID: category, Kind: kind, MemberIDs: members})
		if err != nil {
			return id.ID{}, err
		}
		return written.Value.ID, nil
	}
	category, err := store.CreateCategory(ctx, workspaceID, developer, "Product")
	if err != nil {
		return err
	}
	product := category.Value.ID
	engineering, err := channel("engineering", "Code, reviews and incidents", chat.KindPublic, &product, []id.ID{member})
	if err != nil {
		return err
	}
	if _, err := channel("design", "Screens, flows and words", chat.KindPublic, &product, []id.ID{}); err != nil {
		return err
	}
	leadership, err := channel("leadership", "Planning and hiring", chat.KindPrivate, nil, []id.ID{})
	if err != nil {
		return err
	}
	if _, err := send(developer, general, nil, "Morning. The release branch is cut, the changelog is in the doc."); err != nil {
		return err
	}
	question, err := send(member, general, nil,
		"Should the import run in the background, or keep the dialog open until it ends?")
	if err != nil {
		return err
	}
	for _, reply := range []struct {
		author id.ID
		body   string
	}{
		{developer, "Background. A dialog that stays open for minutes gets closed by accident."},
		{member, "Agreed. I will add a toast with a link when it ends."},
	} {
		if _, err := send(reply.author, general, &question, reply.body); err != nil {
			return err
		}
	}
	if _, err := send(developer, engineering, nil, "The migration for task labels is ready for review."); err != nil {
		return err
	}
	if _, err := send(member, engineering, nil,
		fmt.Sprintf("<@%s> can you check the import on staging? It uses your parser.", developer)); err != nil {
		return err
	}
	if _, err := send(developer, leadership, nil, "Budget for the next quarter is in the doc. Comments by Friday."); err != nil {
		return err
	}
	dm, err := store.OpenDm(ctx, workspaceID, member, []id.ID{developer})
	if err != nil {
		return err
	}
	_, err = send(member, dm.Value.ID, nil, "Do you have ten minutes for the import question?")
	return err
}
