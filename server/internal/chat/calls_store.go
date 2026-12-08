package chat

// calls_store.go: calls in a conversation (repositories/chat/calls.rs). A call belongs to one conversation, so its
// readers (members; every workspace member for a public channel) get its events on the chat topic. The unkept
// signals of a call write (rings, ring stops, a replaced device) go out on the call topic after the commit
// (callSignals).

import (
	"context"
	"database/sql"
	"errors"
	"strings"
	"unicode/utf8"

	"github.com/coollabsio/orbit/server/internal/platform/db"
	"github.com/coollabsio/orbit/server/internal/platform/id"
	"github.com/coollabsio/orbit/server/internal/platform/timestamp"
)

const (
	// RingMillis is how long a DM call rings.
	RingMillis = 30_000
	// StaleMillis: a device that sends no heartbeat for this long has left.
	StaleMillis = 30_000
	// InlineSignalBytes: a longer signal payload goes out on the live socket without it; the device reads it.
	InlineSignalBytes = 6000
	// A user starts at most startsPerWindow calls in startWindowMillis (joining a call is not limited).
	startsPerWindow   = 10
	startWindowMillis = 60_000
	maxDeviceIDChars  = 64
)

type CallRecord struct {
	ID             id.ID `json:"id"`
	ConversationID id.ID `json:"conversation_id"`
	StartedBy      id.ID `json:"started_by"`
	StartedAt      int64 `json:"started_at"`
	// p2p: the devices send media to each other. sfu: through Orbit's SFU.
	Route string `json:"route"`
	// Grows each time the call moves to an SFU (or another one): devices reconnect when it changes.
	SfuEpoch int64 `json:"sfu_epoch"`
	// The devices in the call, in join order.
	Participants []CallParticipantRecord `json:"participants"`
	// Who a DM call rang, and what each of them did.
	Invites []CallInviteRecord `json:"invites"`
}

type CallParticipantRecord struct {
	ID       id.ID `json:"id"`
	UserID   id.ID `json:"user_id"`
	JoinedAt int64 `json:"joined_at"`
	Muted    bool  `json:"muted"`
	Deafened bool  `json:"deafened"`
	Camera   bool  `json:"camera"`
	Screen   bool  `json:"screen"`
}

type CallInviteRecord struct {
	UserID id.ID `json:"user_id"`
	// ringing, declined, missed or joined.
	State string `json:"state"`
}

// CallSummary is the call of a chat row (MessageRecord.Call).
type CallSummary struct {
	CallID    id.ID  `json:"call_id"`
	StartedAt int64  `json:"started_at"`
	EndedAt   *int64 `json:"ended_at"`
	// People who were in the call.
	ParticipantCount int64 `json:"participant_count"`
	// Nobody answered a call that rang.
	Missed bool `json:"missed"`
}

// JoinPolicy is how a join may place its call: the limits, and this server's SFU if it runs one.
type JoinPolicy struct {
	P2PLimit  uint8
	MaxPeople uint8
	// Every call through the SFU (Relay mode).
	Relay bool
	// This server's id when it runs an SFU; empty otherwise.
	SfuServer string
	// Whether a server (an SFU node) still runs.
	Alive func(server string) bool
}

// CallFlags is a change of a device's state; nil keeps a flag.
type CallFlags struct {
	Muted    *bool `json:"muted"`
	Deafened *bool `json:"deafened"`
	Camera   *bool `json:"camera"`
	Screen   *bool `json:"screen"`
}

// callSignals are the unkept signals a call write causes, sent after it (topic call).
type callSignals struct {
	// A DM call started: it rings these users.
	ring *ringSignal
	// The user's devices stop ringing.
	ringStop []ringStopSignal
	// Another device of the user took the place of participant.
	replaced []replacedSignal
}

type ringSignal struct {
	users []id.ID
	call  CallRecord
}

type ringStopSignal struct{ user, call id.ID }

type replacedSignal struct{ user, call, participant id.ID }

// callJoined is a join: the call, the caller's device in it, and the signals to send.
type callJoined struct {
	call          CallRecord
	participantID id.ID
	signals       callSignals
}

// callRow is one calls row.
type callRow struct {
	id, workspaceID, conversationID, startedBy id.ID
	endedAt                                    *int64
}

// callTarget is the call a join must go to: none (the open call, or a new one), the call a dropped device comes
// back to, or the call whose ring the user answers.
type callTarget struct {
	call   *id.ID
	answer bool
}

// rejoin is a dropped device coming back: it does not take the call from another device of the user.
func (t callTarget) rejoin() bool { return t.call != nil && !t.answer }

// otherDevice is the caller's device in a call of another workspace.
type otherDevice struct{ workspaceID, callID, participantID id.ID }

// JoinCall starts the call of a conversation, or joins its open call, from one device. A public channel that the
// caller is not in is joined first. The caller's device in another call of the workspace (or another of its
// devices) leaves.
//
// target.call is the one call the device may join: it joins only while that call is open, so it never starts a new
// one. Without answer it is the call the device was dropped from (a lost connection), and it comes back only while
// no other device of the caller is in a call.
func (s *Store) joinCall(ctx context.Context, workspaceID, actorID, conversationID id.ID, deviceID string,
	target callTarget, policy JoinPolicy, now timestamp.Millis) (*Written[callJoined], error) {
	deviceID = strings.TrimSpace(deviceID)
	if deviceID == "" || utf8.RuneCountInString(deviceID) > maxDeviceIDChars {
		return nil, invalid("device_id")
	}
	tx, err := s.db.WorkspaceTransaction(ctx, workspaceID.String())
	if err != nil {
		return nil, err
	}
	defer tx.Rollback()
	a, err := loadAccess(ctx, tx, workspaceID, actorID, conversationID)
	if err != nil {
		return nil, err
	}
	if err := a.requireOpen(); err != nil {
		return nil, err
	}
	e := &events{}
	if a.member == nil {
		if err := s.joinPublic(ctx, tx, workspaceID, actorID, conversationID, now, e); err != nil {
			return nil, err
		}
	}
	var signals callSignals
	open, err := openCallID(ctx, tx, conversationID)
	if err != nil {
		return nil, err
	}
	if target.call != nil && (open == nil || *open != *target.call) {
		return nil, ErrNotFound
	}
	// The caller's device in a call of this workspace leaves it (the route moved one in another workspace out
	// first). A rejoin from the same device is a new participant too: its old connections are gone.
	current, err := currentDevice(ctx, tx, actorID, workspaceID)
	if err != nil {
		return nil, err
	}
	if current != nil {
		if target.rejoin() && current.device != deviceID {
			return nil, conflict("You are in a call on another device.")
		}
		settle := open == nil || current.callID != *open
		if err := s.leaveDevice(ctx, tx, current.callID, current.participantID, now, settle, e, &signals); err != nil {
			return nil, err
		}
		if current.device != deviceID {
			signals.replaced = append(signals.replaced, replacedSignal{actorID, current.callID, current.participantID})
		}
	}
	var callID id.ID
	var ringing []id.ID
	if open != nil {
		callID = *open
	} else {
		sfuServer := ""
		if policy.Relay {
			sfuServer = policy.SfuServer
		}
		callID, ringing, err = s.startCall(ctx, tx, workspaceID, conversationID, a.conversation.Kind, actorID,
			sfuServer, now, e)
		if err != nil {
			return nil, err
		}
	}
	var openDevices int64
	if err := tx.QueryRowContext(ctx,
		"SELECT COUNT(*) FROM call_participants WHERE call_id = $1 AND left_at IS NULL", callID).Scan(&openDevices); err != nil {
		return nil, err
	}
	if err := placeCall(ctx, tx, callID, openDevices, policy); err != nil {
		return nil, err
	}
	participantID := id.New()
	if _, err := tx.ExecContext(ctx,
		"INSERT INTO call_participants (id, call_id, user_id, device_id, joined_at, last_seen_at) "+
			"VALUES ($1, $2, $3, $4, $5, $6)", participantID, callID, actorID, deviceID, now, now); err != nil {
		// A device of the caller joined a call of another workspace (under that workspace's lock) since the
		// route moved the caller out of it.
		if db.IsUniqueViolation(err) {
			return nil, conflict("You are in a call on another device.")
		}
		return nil, err
	}
	answered, err := tx.ExecContext(ctx,
		"UPDATE call_invites SET state = 'joined' WHERE call_id = $1 AND user_id = $2 AND state <> 'joined'",
		callID, actorID)
	if err != nil {
		return nil, err
	}
	if n, err := answered.RowsAffected(); err != nil {
		return nil, err
	} else if n > 0 {
		signals.ringStop = append(signals.ringStop, ringStopSignal{actorID, callID})
	}
	call, err := callRecord(ctx, tx, callID)
	if err != nil {
		return nil, err
	}
	if len(ringing) > 0 {
		signals.ring = &ringSignal{users: ringing, call: call}
	}
	e.conversation(conversationID, CallUpdated{Call: call})
	return finish(ctx, tx, e, callJoined{call: call, participantID: participantID, signals: signals})
}

// leaveCall: the device leaves its call; the call ends when nobody is left. Leaving twice changes nothing.
func (s *Store) leaveCall(ctx context.Context, workspaceID, actorID, callID, participantID id.ID,
	now timestamp.Millis) (*Written[callSignals], error) {
	tx, err := s.db.WorkspaceTransaction(ctx, workspaceID.String())
	if err != nil {
		return nil, err
	}
	defer tx.Rollback()
	if _, err := loadActor(ctx, tx, workspaceID, actorID); err != nil {
		return nil, err
	}
	call, err := loadCall(ctx, tx, workspaceID, callID)
	if err != nil {
		return nil, err
	}
	e := &events{}
	var signals callSignals
	open, err := ownDevice(ctx, tx, call.id, participantID, actorID, true)
	if err != nil {
		return nil, err
	}
	if open {
		if err := s.leaveDevice(ctx, tx, call.id, participantID, now, true, e, &signals); err != nil {
			return nil, err
		}
	} else if known, err := ownDevice(ctx, tx, call.id, participantID, actorID, false); err != nil {
		return nil, err
	} else if !known {
		return nil, ErrNotFound
	}
	return finish(ctx, tx, e, signals)
}

// setCallFlags: mute, deafen, camera and screen of the caller's device.
func (s *Store) setCallFlags(ctx context.Context, workspaceID, actorID, callID, participantID id.ID,
	flags CallFlags) (*Written[struct{}], error) {
	tx, err := s.db.WorkspaceTransaction(ctx, workspaceID.String())
	if err != nil {
		return nil, err
	}
	defer tx.Rollback()
	if _, err := loadActor(ctx, tx, workspaceID, actorID); err != nil {
		return nil, err
	}
	call, err := loadCall(ctx, tx, workspaceID, callID)
	if err != nil {
		return nil, err
	}
	if open, err := ownDevice(ctx, tx, call.id, participantID, actorID, true); err != nil {
		return nil, err
	} else if !open {
		return nil, ErrNotFound
	}
	if _, err := tx.ExecContext(ctx,
		"UPDATE call_participants SET muted = COALESCE($1, muted), deafened = COALESCE($2, deafened), "+
			"camera = COALESCE($3, camera), screen = COALESCE($4, screen) WHERE id = $5",
		flagOrNil(flags.Muted), flagOrNil(flags.Deafened), flagOrNil(flags.Camera), flagOrNil(flags.Screen),
		participantID); err != nil {
		return nil, err
	}
	record, err := callRecord(ctx, tx, call.id)
	if err != nil {
		return nil, err
	}
	e := &events{}
	e.conversation(call.conversationID, CallUpdated{Call: record})
	return finish(ctx, tx, e, struct{}{})
}

// callHeartbeat: the device is still there. ErrNotFound when it is no longer in the call (it dropped out, or
// another device replaced it), or its user left the workspace. One atomic statement, outside a write lock.
func (s *Store) callHeartbeat(ctx context.Context, workspaceID, actorID, callID, participantID id.ID,
	now timestamp.Millis) error {
	result, err := s.db.Pool().ExecContext(ctx,
		"UPDATE call_participants SET last_seen_at = $1 WHERE id = $2 AND call_id = $3 AND user_id = $4 "+
			"AND left_at IS NULL AND call_id IN (SELECT id FROM calls WHERE workspace_id = $5) "+
			"AND EXISTS (SELECT 1 FROM memberships w WHERE w.workspace_id = $5 AND w.user_id = $4)",
		now, participantID, callID, actorID, workspaceID)
	if err != nil {
		return err
	}
	touched, err := result.RowsAffected()
	if err != nil {
		return err
	}
	if touched == 0 {
		return ErrNotFound
	}
	return nil
}

// openCalls is the open calls in the caller's conversations.
func (s *Store) openCalls(ctx context.Context, workspaceID, actorID id.ID) ([]CallRecord, error) {
	q := s.db.Pool()
	if _, err := loadActor(ctx, q, workspaceID, actorID); err != nil {
		return nil, err
	}
	ids, err := scanIDs(ctx, q, "SELECT c.id FROM calls c JOIN chat_members m ON m.conversation_id = c.conversation_id "+
		"AND m.user_id = $2 WHERE c.workspace_id = $1 AND c.ended_at IS NULL ORDER BY c.started_at, c.id",
		workspaceID, actorID)
	if err != nil {
		return nil, err
	}
	calls := make([]CallRecord, 0, len(ids))
	for _, callID := range ids {
		call, err := callRecord(ctx, q, callID)
		if err != nil {
			return nil, err
		}
		calls = append(calls, call)
	}
	return calls, nil
}

// startCall is a new call in a conversation, with its chat row. A DM call rings its other members: they are
// returned.
func (s *Store) startCall(ctx context.Context, q db.Querier, workspaceID, conversationID id.ID, kind ConversationKind,
	actorID id.ID, sfuServer string, now timestamp.Millis, e *events) (id.ID, []id.ID, error) {
	// Starting and leaving calls over and over would ring someone over and over.
	var started int64
	if err := q.QueryRowContext(ctx, "SELECT COUNT(*) FROM calls WHERE started_by = $1 AND started_at > $2",
		actorID, now.Int64()-startWindowMillis).Scan(&started); err != nil {
		return id.ID{}, nil, err
	}
	if started >= startsPerWindow {
		return id.ID{}, nil, conflict("You started too many calls. Wait a minute, then try again.")
	}
	callID := id.New()
	rings := kind == KindDm
	var ringUntil *int64
	if rings {
		until := now.Int64() + RingMillis
		ringUntil = &until
	}
	route, node := "p2p", (*string)(nil)
	if sfuServer != "" {
		route, node = "sfu", &sfuServer
	}
	if _, err := q.ExecContext(ctx,
		"INSERT INTO calls (id, workspace_id, conversation_id, started_by, started_at, ring_until, route, sfu_node) "+
			"VALUES ($1, $2, $3, $4, $5, $6, $7, $8)",
		callID, workspaceID, conversationID, actorID, now, ringUntil, route, node); err != nil {
		return id.ID{}, nil, err
	}
	var ringing []id.ID
	if rings {
		members, err := memberIDs(ctx, q, conversationID)
		if err != nil {
			return id.ID{}, nil, err
		}
		for _, userID := range members {
			if userID == actorID {
				continue
			}
			if _, err := q.ExecContext(ctx,
				"INSERT INTO call_invites (call_id, user_id, state) VALUES ($1, $2, 'ringing')", callID, userID); err != nil {
				return id.ID{}, nil, err
			}
			ringing = append(ringing, userID)
		}
	}
	row, err := s.addCallRow(ctx, q, conversationID, actorID, callID, now)
	if err != nil {
		return id.ID{}, nil, err
	}
	e.conversation(conversationID, MessageCreated{Message: *row})
	e.counted = &conversationID
	return callID, ringing, nil
}

// leaveDevice: the device leaves. With settle, the call ends when nobody is left in it, and changes for its readers
// otherwise.
func (s *Store) leaveDevice(ctx context.Context, q db.Querier, callID, participantID id.ID, now timestamp.Millis,
	settle bool, e *events, signals *callSignals) error {
	if _, err := q.ExecContext(ctx, "UPDATE call_participants SET left_at = $1 WHERE id = $2 AND left_at IS NULL",
		now, participantID); err != nil {
		return err
	}
	if settle {
		return s.settleCall(ctx, q, callID, now, e, signals)
	}
	return nil
}

// settleCall, after a device left or a ring ended: the call ends when nobody is in it, or when only its caller
// waits and nobody it rang can still answer. Otherwise its readers get its new state.
func (s *Store) settleCall(ctx context.Context, q db.Querier, callID id.ID, now timestamp.Millis, e *events,
	signals *callSignals) error {
	call, err := loadCallRow(ctx, q, callID)
	if err != nil {
		return err
	}
	if call.endedAt != nil {
		return nil
	}
	record, err := callRecord(ctx, q, callID)
	if err != nil {
		return err
	}
	onlyCaller := true
	for _, participant := range record.Participants {
		if participant.UserID != call.startedBy {
			onlyCaller = false
		}
	}
	unanswered := len(record.Invites) > 0
	for _, invite := range record.Invites {
		if invite.State == "ringing" || invite.State == "joined" {
			unanswered = false
		}
	}
	if len(record.Participants) == 0 || (onlyCaller && unanswered) {
		return s.endCall(ctx, q, call, now, e, signals)
	}
	e.conversation(call.conversationID, CallUpdated{Call: record})
	return nil
}

// endCall ends a call: every device leaves, rings stop, and its chat row shows how it went.
func (s *Store) endCall(ctx context.Context, q db.Querier, call *callRow, now timestamp.Millis, e *events,
	signals *callSignals) error {
	ringing, err := scanIDs(ctx, q, "SELECT user_id FROM call_invites WHERE call_id = $1 AND state = 'ringing'", call.id)
	if err != nil {
		return err
	}
	for _, userID := range ringing {
		signals.ringStop = append(signals.ringStop, ringStopSignal{userID, call.id})
	}
	if _, err := q.ExecContext(ctx,
		"UPDATE call_invites SET state = 'missed' WHERE call_id = $1 AND state = 'ringing'", call.id); err != nil {
		return err
	}
	var invited, others int64
	if err := q.QueryRowContext(ctx, "SELECT COUNT(*) FROM call_invites WHERE call_id = $1", call.id).Scan(&invited); err != nil {
		return err
	}
	if err := q.QueryRowContext(ctx, "SELECT COUNT(*) FROM call_participants WHERE call_id = $1 AND user_id <> $2",
		call.id, call.startedBy).Scan(&others); err != nil {
		return err
	}
	missed := invited > 0 && others == 0
	if _, err := q.ExecContext(ctx,
		"UPDATE call_participants SET left_at = $1 WHERE call_id = $2 AND left_at IS NULL", now, call.id); err != nil {
		return err
	}
	if _, err := q.ExecContext(ctx, "UPDATE calls SET ended_at = $1, ring_until = NULL, missed = $2 WHERE id = $3",
		now, db.Flag(missed), call.id); err != nil {
		return err
	}
	var messageID id.ID
	err = q.QueryRowContext(ctx, "SELECT id FROM chat_messages WHERE call_id = $1", call.id).Scan(&messageID)
	switch {
	case errors.Is(err, sql.ErrNoRows):
	case err != nil:
		return err
	default:
		body := callEndedBody
		if missed {
			body = callMissedBody
		}
		if _, err := q.ExecContext(ctx, "UPDATE chat_messages SET body = $1 WHERE id = $2", body, messageID); err != nil {
			return err
		}
		message, err := s.loadMessage(ctx, q, messageID)
		if err != nil {
			return err
		}
		if message != nil {
			e.conversation(call.conversationID, MessageUpdated{Message: *message})
		}
	}
	e.conversation(call.conversationID, CallEnded{CallID: call.id, ConversationID: call.conversationID})
	return nil
}

// placeCall makes room for one more device: a peer-to-peer call past its limit moves to this server's SFU, an SFU
// call whose server stopped moves to this one (devices reconnect on the new epoch), and a call at its most people
// is full.
func placeCall(ctx context.Context, q db.Querier, callID id.ID, openDevices int64, policy JoinPolicy) error {
	var route string
	var node *string
	if err := q.QueryRowContext(ctx, "SELECT route, sfu_node FROM calls WHERE id = $1", callID).Scan(&route, &node); err != nil {
		return err
	}
	devices := openDevices + 1
	full := conflict("The call is full.")
	moveTo := func(server string) error {
		_, err := q.ExecContext(ctx,
			"UPDATE calls SET route = 'sfu', sfu_node = $1, sfu_epoch = sfu_epoch + 1 WHERE id = $2", server, callID)
		return err
	}
	if route == "p2p" {
		if devices <= int64(policy.P2PLimit) {
			return nil
		}
		if policy.SfuServer == "" || devices > int64(policy.MaxPeople) {
			return full
		}
		return moveTo(policy.SfuServer)
	}
	if devices > int64(policy.MaxPeople) {
		return full
	}
	if policy.SfuServer != "" && node != nil && *node != policy.SfuServer && (policy.Alive == nil || !policy.Alive(*node)) {
		return moveTo(policy.SfuServer)
	}
	return nil
}

// openCallID is the open call of a conversation.
func openCallID(ctx context.Context, q db.Querier, conversationID id.ID) (*id.ID, error) {
	var callID id.ID
	err := q.QueryRowContext(ctx, "SELECT id FROM calls WHERE conversation_id = $1 AND ended_at IS NULL",
		conversationID).Scan(&callID)
	if errors.Is(err, sql.ErrNoRows) {
		return nil, nil
	}
	if err != nil {
		return nil, err
	}
	return &callID, nil
}

type device struct {
	participantID, callID id.ID
	device                string
}

// currentDevice is the user's device in a call of workspaceID.
func currentDevice(ctx context.Context, q db.Querier, userID, workspaceID id.ID) (*device, error) {
	var d device
	err := q.QueryRowContext(ctx,
		"SELECT p.id, p.call_id, p.device_id FROM call_participants p JOIN calls c ON c.id = p.call_id "+
			"WHERE p.user_id = $1 AND p.left_at IS NULL AND c.workspace_id = $2", userID, workspaceID).
		Scan(&d.participantID, &d.callID, &d.device)
	if errors.Is(err, sql.ErrNoRows) {
		return nil, nil
	}
	if err != nil {
		return nil, err
	}
	return &d, nil
}

// ownDevice: the device is the user's and in the call; with open, it has not left either.
func ownDevice(ctx context.Context, q db.Querier, callID, participantID, userID id.ID, open bool) (bool, error) {
	query := "SELECT EXISTS(SELECT 1 FROM call_participants WHERE id = $1 AND call_id = $2 AND user_id = $3"
	if open {
		query += " AND left_at IS NULL"
	}
	var found db.Flag
	err := q.QueryRowContext(ctx, query+")", participantID, callID, userID).Scan(&found)
	return bool(found), err
}

// loadCall is a call of the workspace.
func loadCall(ctx context.Context, q db.Querier, workspaceID, callID id.ID) (*callRow, error) {
	call, err := loadCallRow(ctx, q, callID)
	if err != nil {
		return nil, err
	}
	if call.workspaceID != workspaceID {
		return nil, ErrNotFound
	}
	return call, nil
}

func loadCallRow(ctx context.Context, q db.Querier, callID id.ID) (*callRow, error) {
	var call callRow
	err := q.QueryRowContext(ctx,
		"SELECT id, workspace_id, conversation_id, started_by, ended_at FROM calls WHERE id = $1", callID).
		Scan(&call.id, &call.workspaceID, &call.conversationID, &call.startedBy, &call.endedAt)
	if errors.Is(err, sql.ErrNoRows) {
		return nil, ErrNotFound
	}
	if err != nil {
		return nil, err
	}
	return &call, nil
}

func callRecord(ctx context.Context, q db.Querier, callID id.ID) (CallRecord, error) {
	var call CallRecord
	err := q.QueryRowContext(ctx,
		"SELECT id, conversation_id, started_by, started_at, route, sfu_epoch FROM calls WHERE id = $1", callID).
		Scan(&call.ID, &call.ConversationID, &call.StartedBy, &call.StartedAt, &call.Route, &call.SfuEpoch)
	if errors.Is(err, sql.ErrNoRows) {
		return CallRecord{}, ErrNotFound
	}
	if err != nil {
		return CallRecord{}, err
	}
	rows, err := q.QueryContext(ctx,
		"SELECT id, user_id, joined_at, muted, deafened, camera, screen FROM call_participants "+
			"WHERE call_id = $1 AND left_at IS NULL ORDER BY joined_at, id", callID)
	if err != nil {
		return CallRecord{}, err
	}
	call.Participants = []CallParticipantRecord{}
	for rows.Next() {
		var p CallParticipantRecord
		var muted, deafened, camera, screen db.Flag
		if err := rows.Scan(&p.ID, &p.UserID, &p.JoinedAt, &muted, &deafened, &camera, &screen); err != nil {
			rows.Close()
			return CallRecord{}, err
		}
		p.Muted, p.Deafened, p.Camera, p.Screen = bool(muted), bool(deafened), bool(camera), bool(screen)
		call.Participants = append(call.Participants, p)
	}
	rows.Close()
	if err := rows.Err(); err != nil {
		return CallRecord{}, err
	}
	rows, err = q.QueryContext(ctx, "SELECT user_id, state FROM call_invites WHERE call_id = $1 ORDER BY user_id", callID)
	if err != nil {
		return CallRecord{}, err
	}
	defer rows.Close()
	call.Invites = []CallInviteRecord{}
	for rows.Next() {
		var invite CallInviteRecord
		if err := rows.Scan(&invite.UserID, &invite.State); err != nil {
			return CallRecord{}, err
		}
		call.Invites = append(call.Invites, invite)
	}
	return call, rows.Err()
}

// callsToSweep is the open calls that the sweeper must look at: a ring that timed out, a device with no heartbeat
// or no longer a member, or nobody in the call. (workspace, call).
func (s *Store) callsToSweep(ctx context.Context, now timestamp.Millis) ([][2]id.ID, error) {
	rows, err := s.db.Pool().QueryContext(ctx,
		"SELECT c.workspace_id, c.id FROM calls c WHERE c.ended_at IS NULL AND (c.ring_until < $1 "+
			"OR EXISTS (SELECT 1 FROM call_participants p WHERE p.call_id = c.id AND p.left_at IS NULL "+
			"AND (p.last_seen_at < $2 OR "+notAMember+")) "+
			"OR NOT EXISTS (SELECT 1 FROM call_participants p WHERE p.call_id = c.id AND p.left_at IS NULL))",
		now, now.Int64()-StaleMillis)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	var calls [][2]id.ID
	for rows.Next() {
		var call [2]id.ID
		if err := rows.Scan(&call[0], &call[1]); err != nil {
			return nil, err
		}
		calls = append(calls, call)
	}
	return calls, rows.Err()
}

// sweepCall ends the rings of a call that timed out and drops the devices with no heartbeat or no membership; the
// call ends when that leaves nobody who can talk.
func (s *Store) sweepCall(ctx context.Context, workspaceID, callID id.ID, now timestamp.Millis) (*Written[callSignals], error) {
	tx, err := s.db.WorkspaceTransaction(ctx, workspaceID.String())
	if err != nil {
		return nil, err
	}
	defer tx.Rollback()
	call, err := loadCallRow(ctx, tx, callID)
	if err != nil {
		return nil, err
	}
	e := &events{}
	var signals callSignals
	if call.endedAt == nil {
		timedOut, err := scanIDs(ctx, tx, "SELECT i.user_id FROM call_invites i JOIN calls c ON c.id = i.call_id "+
			"WHERE i.call_id = $1 AND i.state = 'ringing' AND c.ring_until < $2", call.id, now)
		if err != nil {
			return nil, err
		}
		if len(timedOut) > 0 {
			if _, err := tx.ExecContext(ctx,
				"UPDATE call_invites SET state = 'missed' WHERE call_id = $1 AND state = 'ringing'", call.id); err != nil {
				return nil, err
			}
			for _, userID := range timedOut {
				signals.ringStop = append(signals.ringStop, ringStopSignal{userID, call.id})
			}
		}
		if _, err := tx.ExecContext(ctx, "UPDATE calls SET ring_until = NULL WHERE id = $1 AND ring_until < $2",
			call.id, now); err != nil {
			return nil, err
		}
		// No heartbeat for a while, or no longer a member of the workspace or the conversation.
		if _, err := tx.ExecContext(ctx,
			"UPDATE call_participants SET left_at = $1 WHERE call_id = $2 AND left_at IS NULL "+
				"AND (last_seen_at < $3 OR EXISTS (SELECT 1 FROM calls c WHERE c.id = call_participants.call_id "+
				"AND "+notAMemberOfRow+"))", now, call.id, now.Int64()-StaleMillis); err != nil {
			return nil, err
		}
		if err := s.settleCall(ctx, tx, call.id, now, e, &signals); err != nil {
			return nil, err
		}
	}
	return finish(ctx, tx, e, signals)
}

// dropMember: a member left or was removed from a conversation; its device leaves the conversation's call. Only
// DMs ring, and nobody leaves a DM: there are no rings to stop.
func (s *Store) dropMember(ctx context.Context, q db.Querier, conversationID, userID id.ID, now timestamp.Millis,
	e *events) error {
	var participantID, callID id.ID
	err := q.QueryRowContext(ctx,
		"SELECT p.id, p.call_id FROM call_participants p JOIN calls c ON c.id = p.call_id "+
			"WHERE c.conversation_id = $1 AND p.user_id = $2 AND p.left_at IS NULL", conversationID, userID).
		Scan(&participantID, &callID)
	if errors.Is(err, sql.ErrNoRows) {
		return nil
	}
	if err != nil {
		return err
	}
	var signals callSignals
	return s.leaveDevice(ctx, q, callID, participantID, now, true, e, &signals)
}

// A participant p of call c who left the workspace or the conversation.
const notAMember = "(NOT EXISTS (SELECT 1 FROM memberships w WHERE w.workspace_id = c.workspace_id " +
	"AND w.user_id = p.user_id) OR NOT EXISTS (SELECT 1 FROM chat_members m " +
	"WHERE m.conversation_id = c.conversation_id AND m.user_id = p.user_id))"

// notAMemberOfRow is notAMember for the call_participants row being updated.
const notAMemberOfRow = "(NOT EXISTS (SELECT 1 FROM memberships w WHERE w.workspace_id = c.workspace_id " +
	"AND w.user_id = call_participants.user_id) OR NOT EXISTS (SELECT 1 FROM chat_members m " +
	"WHERE m.conversation_id = c.conversation_id AND m.user_id = call_participants.user_id))"

// deviceInOtherWorkspace is the caller's device in a call of another workspace.
func (s *Store) deviceInOtherWorkspace(ctx context.Context, workspaceID, actorID id.ID) (*otherDevice, error) {
	var d otherDevice
	err := s.db.Pool().QueryRowContext(ctx,
		"SELECT c.workspace_id, p.call_id, p.id FROM call_participants p JOIN calls c ON c.id = p.call_id "+
			"WHERE p.user_id = $1 AND p.left_at IS NULL AND c.workspace_id <> $2", actorID, workspaceID).
		Scan(&d.workspaceID, &d.callID, &d.participantID)
	if errors.Is(err, sql.ErrNoRows) {
		return nil, nil
	}
	if err != nil {
		return nil, err
	}
	return &d, nil
}

// dropOwnDevice: the caller's own device leaves its call, without a membership check (the caller may have left
// that workspace). Its events belong to the call's workspace.
func (s *Store) dropOwnDevice(ctx context.Context, workspaceID, actorID, callID, participantID id.ID,
	now timestamp.Millis) (*Written[callSignals], error) {
	tx, err := s.db.WorkspaceTransaction(ctx, workspaceID.String())
	if err != nil {
		return nil, err
	}
	defer tx.Rollback()
	e := &events{}
	var signals callSignals
	open, err := ownDevice(ctx, tx, callID, participantID, actorID, true)
	if err != nil {
		return nil, err
	}
	if open {
		if err := s.leaveDevice(ctx, tx, callID, participantID, now, true, e, &signals); err != nil {
			return nil, err
		}
		signals.replaced = append(signals.replaced, replacedSignal{actorID, callID, participantID})
	}
	return finish(ctx, tx, e, signals)
}

func flagOrNil(value *bool) any {
	if value == nil {
		return nil
	}
	return db.Flag(*value)
}

const (
	// signalKeepMillis: signals are kept this long, for a device that missed one on its socket.
	signalKeepMillis = 60_000
	maxSignalBytes   = 65_536
)

// CallSignalRecord is a WebRTC signal for one device: a session description or an ICE candidate, as JSON.
type CallSignalRecord struct {
	// UUIDv7: read the ones after the last one a device has.
	ID id.ID `json:"id"`
	// The participant that sent it, or sfu for Orbit's SFU.
	From string `json:"from"`
	// description or candidate.
	Kind string `json:"kind"`
	// Null on the live socket when it is longer than InlineSignalBytes: read it with GET …/signals.
	Payload *string `json:"payload"`
}

// sentSignal is a stored signal and the user whose device it is for.
type sentSignal struct {
	toUser, toParticipant id.ID
	signal                CallSignalRecord
}

func validSignalKind(kind string) bool { return kind == "description" || kind == "candidate" }

// sendCallSignal stores a signal from the caller's device to another device of the same call.
func (s *Store) sendCallSignal(ctx context.Context, workspaceID, actorID, callID, from, to id.ID, kind, payload string,
	now timestamp.Millis) (*sentSignal, error) {
	if !validSignalKind(kind) {
		return nil, invalid("kind")
	}
	if len(payload) > maxSignalBytes {
		return nil, invalid("payload")
	}
	tx, err := s.db.WorkspaceTransaction(ctx, workspaceID.String())
	if err != nil {
		return nil, err
	}
	defer tx.Rollback()
	if _, err := loadActor(ctx, tx, workspaceID, actorID); err != nil {
		return nil, err
	}
	if _, err := loadCall(ctx, tx, workspaceID, callID); err != nil {
		return nil, err
	}
	if open, err := ownDevice(ctx, tx, callID, from, actorID, true); err != nil {
		return nil, err
	} else if !open {
		return nil, ErrNotFound
	}
	var toUser id.ID
	err = tx.QueryRowContext(ctx,
		"SELECT user_id FROM call_participants WHERE id = $1 AND call_id = $2 AND left_at IS NULL", to, callID).
		Scan(&toUser)
	if errors.Is(err, sql.ErrNoRows) {
		return nil, ErrNotFound
	}
	if err != nil {
		return nil, err
	}
	signalID := id.New()
	if _, err := tx.ExecContext(ctx,
		"INSERT INTO call_signals (id, call_id, from_participant, to_participant, kind, payload, created_at) "+
			"VALUES ($1, $2, $3, $4, $5, $6, $7)", signalID, callID, from, to, kind, payload, now); err != nil {
		return nil, err
	}
	if err := tx.Commit(); err != nil {
		return nil, err
	}
	return &sentSignal{toUser: toUser, toParticipant: to,
		signal: CallSignalRecord{ID: signalID, From: from.String(), Kind: kind, Payload: &payload}}, nil
}

// callSignals is the signals for the caller's device after after, oldest first: from the other devices and from
// the SFU, in one order (both ids are UUIDv7).
func (s *Store) callSignals(ctx context.Context, workspaceID, actorID, callID, participantID id.ID,
	after *id.ID) ([]CallSignalRecord, error) {
	q := s.db.Pool()
	if _, err := loadActor(ctx, q, workspaceID, actorID); err != nil {
		return nil, err
	}
	if _, err := loadCall(ctx, q, workspaceID, callID); err != nil {
		return nil, err
	}
	if own, err := ownDevice(ctx, q, callID, participantID, actorID, false); err != nil {
		return nil, err
	} else if !own {
		return nil, ErrNotFound
	}
	cursor := ""
	if after != nil {
		cursor = after.String()
	}
	rows, err := q.QueryContext(ctx,
		"SELECT id, from_participant, kind, payload FROM call_signals WHERE to_participant = $1 AND id > $2 "+
			"UNION ALL SELECT id, 'sfu' AS from_participant, kind, payload FROM call_sfu_signals "+
			"WHERE participant_id = $1 AND direction = 'out' AND id > $2 ORDER BY id", participantID, cursor)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	signals := []CallSignalRecord{}
	for rows.Next() {
		var signal CallSignalRecord
		var payload string
		if err := rows.Scan(&signal.ID, &signal.From, &signal.Kind, &payload); err != nil {
			return nil, err
		}
		signal.Payload = &payload
		signals = append(signals, signal)
	}
	return signals, rows.Err()
}

// deleteOldCallSignals deletes the signals older than a minute; each DELETE is one atomic statement.
func (s *Store) deleteOldCallSignals(ctx context.Context, now timestamp.Millis) error {
	for _, table := range []string{"call_signals", "call_sfu_signals"} {
		if _, err := s.db.Pool().ExecContext(ctx, "DELETE FROM "+table+" WHERE created_at < $1",
			now.Int64()-signalKeepMillis); err != nil {
			return err
		}
	}
	return nil
}

// declineCall: the caller declines a call that rings for it. A 1:1 call then ends as missed; a group DM call goes
// on while someone else can still answer.
func (s *Store) declineCall(ctx context.Context, workspaceID, actorID, callID id.ID, now timestamp.Millis) (*Written[callSignals], error) {
	tx, err := s.db.WorkspaceTransaction(ctx, workspaceID.String())
	if err != nil {
		return nil, err
	}
	defer tx.Rollback()
	call, err := loadCall(ctx, tx, workspaceID, callID)
	if err != nil {
		return nil, err
	}
	if _, err := loadAccess(ctx, tx, workspaceID, actorID, call.conversationID); err != nil {
		return nil, err
	}
	e := &events{}
	var signals callSignals
	result, err := tx.ExecContext(ctx,
		"UPDATE call_invites SET state = 'declined' WHERE call_id = $1 AND user_id = $2 AND state = 'ringing'",
		call.id, actorID)
	if err != nil {
		return nil, err
	}
	if declined, err := result.RowsAffected(); err != nil {
		return nil, err
	} else if declined > 0 {
		signals.ringStop = append(signals.ringStop, ringStopSignal{actorID, call.id})
		if err := s.settleCall(ctx, tx, call.id, now, e, &signals); err != nil {
			return nil, err
		}
	}
	return finish(ctx, tx, e, signals)
}

// callWorkspace is the workspace of a call; ErrNotFound when there is no such call.
func (s *Store) callWorkspace(ctx context.Context, callID id.ID) (id.ID, error) {
	call, err := loadCallRow(ctx, s.db.Pool(), callID)
	if err != nil {
		return id.ID{}, err
	}
	return call.workspaceID, nil
}
