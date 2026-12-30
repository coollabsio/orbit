package chat

// calls_sfu.go: signals between the devices and the SFU of their call, and the service beside this server's SFU
// (send_chat_call_sfu_signal, run_sfu_service, deliver_sfu; chat_routes/calls.rs). A call's SFU runs on one server
// (calls.sfu_node): a signal posted to another server waits in call_sfu_signals ("in") until the SFU's server takes
// it; what the SFU says to a device is kept there too ("out") and goes out on the device's live sockets.

import (
	"context"
	"database/sql"
	"errors"
	"log/slog"
	"slices"
	"strings"
	"time"

	"github.com/coollabsio/orbit/server/internal/calls/sfu"
	"github.com/coollabsio/orbit/server/internal/httpx"
	"github.com/coollabsio/orbit/server/internal/live"
	"github.com/coollabsio/orbit/server/internal/live/cluster"
	"github.com/coollabsio/orbit/server/internal/platform/db"
	"github.com/coollabsio/orbit/server/internal/platform/id"
	"github.com/coollabsio/orbit/server/internal/platform/timestamp"
)

const (
	// How often the SFU's server reads what other servers kept for it.
	sfuInboxEvery = 100 * time.Millisecond
	// How often it checks its connections against the open devices, and takes over calls whose SFU stopped.
	sfuReconcileEvery = 2 * time.Second
)

func init() {
	extraRoutes = append(extraRoutes, func(r *httpx.Router, h *routes) {
		r.Handle("POST /api/v1/workspaces/{workspace_id}/chat/calls/{call_id}/sfu", h.sendCallSfuSignal)
	})
}

type callSfuBody struct {
	// The caller's device.
	From string `json:"from"`
	// description or candidate.
	Kind string `json:"kind"`
	// JSON of an RTCSessionDescriptionInit (with screen, the stream id of a screen share) or an RTCIceCandidateInit.
	Payload string `json:"payload"`
}

// sendCallSfuSignal: a signal from a device to the SFU of its call. The SFU's server takes it at once; another
// server keeps it for that server to read.
func (h *routes) sendCallSfuSignal(c *httpx.Ctx) error {
	var body callSfuBody
	if err := c.DecodeJSON(&body); err != nil {
		return err
	}
	k, err := h.enter(c)
	if err != nil {
		return err
	}
	callID, err := pathID(c, "call_id")
	if err != nil {
		return err
	}
	participantID, err := bodyID(body.From, "from")
	if err != nil {
		return err
	}
	if !validSignalKind(body.Kind) {
		return problem(invalid("kind"))
	}
	node, err := h.store.sfuNode(c.Context(), k.workspaceID, k.actorID, callID, participantID)
	if err != nil {
		return problem(err)
	}
	if s := sfu.Of(h.store.db); s != nil && node == cluster.Of(h.store.db).Server() {
		if len(body.Payload) > sfu.MaxSignalBytes {
			return problem(invalid("payload"))
		}
		s.Signal(callID, participantID, body.Kind, body.Payload)
	} else if _, err := h.store.storeSfuSignal(c.Context(), callID, participantID, "in", body.Kind, body.Payload,
		timestamp.Now()); err != nil {
		return problem(err)
	}
	return c.NoContent()
}

// RunSfuService runs beside this server's SFU until ctx ends: the SFU's messages go to the devices (kept for a
// minute, and sent on their live sockets); every 100 ms it takes the signals other servers kept for it; every 2 s it
// closes the connections of devices that left and takes over the calls of SFU servers that stopped (their devices
// connect again here). A failed round is logged and tried again: it never stops the server.
func RunSfuService(ctx context.Context, database *db.Database, s *sfu.SFU, out <-chan sfu.Out) error {
	h := &routes{store: NewStore(database), hub: live.Of(database)}
	nodes := cluster.Of(database)
	node := nodes.Server()
	inbox := time.NewTicker(sfuInboxEvery)
	defer inbox.Stop()
	reconcile := time.NewTicker(sfuReconcileEvery)
	defer reconcile.Stop()
	warn := func(what string, err error) {
		if ctx.Err() != nil {
			return
		}
		if db.IsTransientLockError(err) {
			slog.Info(what+" waits for the next round", "error", err.Error())
		} else {
			slog.Warn(what, "error", err.Error())
		}
	}
	for {
		select {
		case <-ctx.Done():
			return nil
		case message, ok := <-out:
			if !ok {
				// The SFU stopped (with ctx): wait for the server to stop too.
				<-ctx.Done()
				return nil
			}
			h.deliverSfu(ctx, message)
		case <-inbox.C:
			signals, err := h.store.takeSfuInbox(ctx, node)
			if err != nil {
				warn("SFU inbox", err)
				continue
			}
			for _, signal := range signals {
				s.Signal(signal.call, signal.participant, signal.kind, signal.payload)
			}
		case <-reconcile.C:
			elsewhere, err := h.store.sfuCallsElsewhere(ctx, node)
			if err != nil {
				warn("SFU calls of stopped servers", err)
			}
			for _, call := range elsewhere {
				if nodes.Alive(call.node) {
					continue
				}
				// No member did this; the move changes no unread counters, so the actor only fills the slot.
				if _, _, err := publish(ctx, h, call.workspaceID, call.callID,
					func(ctx context.Context) (*Written[struct{}], error) {
						return h.store.moveSfuCall(ctx, call.workspaceID, call.callID, call.node, node)
					}); err != nil {
					warn("SFU call not taken over", err)
				}
			}
			open, err := h.store.sfuOpenDevices(ctx, node)
			if err != nil {
				warn("SFU open devices", err)
				continue
			}
			s.Keep(open)
		}
	}
}

// deliverSfu keeps a message of the SFU for its device and sends it on the device's live sockets.
func (h *routes) deliverSfu(ctx context.Context, message sfu.Out) {
	signalID, err := h.store.storeSfuSignal(ctx, message.Call, message.Participant, "out", message.Kind,
		message.Payload, timestamp.Now())
	var userID *id.ID
	if err == nil {
		userID, err = h.store.participantUser(ctx, message.Participant)
	}
	if err != nil || userID == nil {
		slog.Warn("SFU message not delivered", "call", message.Call.String())
		return
	}
	payload := message.Payload
	h.signalDevice(*userID, message.Call, message.Participant,
		CallSignalRecord{ID: signalID, From: "sfu", Kind: message.Kind, Payload: &payload})
}

// sfuNode is the server that runs the SFU of a call, for a signal from the caller's device participantID to it.
// ErrNotFound unless the device is the caller's and in the call; a conflict when the call does not run on an SFU.
func (s *Store) sfuNode(ctx context.Context, workspaceID, actorID, callID, participantID id.ID) (string, error) {
	q := s.db.Pool()
	if _, err := loadActor(ctx, q, workspaceID, actorID); err != nil {
		return "", err
	}
	if _, err := loadCall(ctx, q, workspaceID, callID); err != nil {
		return "", err
	}
	if open, err := ownDevice(ctx, q, callID, participantID, actorID, true); err != nil {
		return "", err
	} else if !open {
		return "", ErrNotFound
	}
	var route string
	var node sql.NullString
	if err := q.QueryRowContext(ctx, "SELECT route, sfu_node FROM calls WHERE id = $1", callID).
		Scan(&route, &node); err != nil {
		return "", err
	}
	if route != "sfu" || !node.Valid {
		return "", conflict("This call does not run on the SFU.")
	}
	return node.String, nil
}

// storeSfuSignal keeps a signal between a device and the SFU: "in" for the SFU's server to read, "out" for the
// device. One atomic statement.
func (s *Store) storeSfuSignal(ctx context.Context, callID, participantID id.ID, direction, kind, payload string,
	now timestamp.Millis) (id.ID, error) {
	if len(payload) > sfu.MaxSignalBytes {
		return id.ID{}, invalid("payload")
	}
	signalID := id.New()
	_, err := s.db.Pool().ExecContext(ctx,
		"INSERT INTO call_sfu_signals (id, call_id, participant_id, direction, kind, payload, created_at) "+
			"VALUES ($1, $2, $3, $4, $5, $6, $7)", signalID, callID, participantID, direction, kind, payload, now)
	return signalID, err
}

// participantUser is the user of a device, for an SFU message to it; nil when there is no such device.
func (s *Store) participantUser(ctx context.Context, participantID id.ID) (*id.ID, error) {
	var userID id.ID
	err := s.db.Pool().QueryRowContext(ctx, "SELECT user_id FROM call_participants WHERE id = $1", participantID).
		Scan(&userID)
	if errors.Is(err, sql.ErrNoRows) {
		return nil, nil
	}
	if err != nil {
		return nil, err
	}
	return &userID, nil
}

type sfuSignal struct {
	signalID, call, participant id.ID
	kind, payload               string
}

// takeSfuInbox is the signals other servers kept for the SFU of node, taken (deleted) as they are read, oldest
// first: none is skipped, whatever the order they were written in. One atomic statement.
func (s *Store) takeSfuInbox(ctx context.Context, node string) ([]sfuSignal, error) {
	rows, err := s.db.Pool().QueryContext(ctx,
		"DELETE FROM call_sfu_signals WHERE direction = 'in' AND call_id IN "+
			"(SELECT id FROM calls WHERE sfu_node = $1 AND ended_at IS NULL) "+
			"RETURNING id, call_id, participant_id, kind, payload", node)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	var signals []sfuSignal
	for rows.Next() {
		var signal sfuSignal
		if err := rows.Scan(&signal.signalID, &signal.call, &signal.participant, &signal.kind,
			&signal.payload); err != nil {
			return nil, err
		}
		signals = append(signals, signal)
	}
	if err := rows.Err(); err != nil {
		return nil, err
	}
	slices.SortFunc(signals, func(a, b sfuSignal) int { return strings.Compare(a.signalID.String(), b.signalID.String()) })
	return signals, nil
}

// sfuOpenDevices is the open devices of every open call on the SFU of node.
func (s *Store) sfuOpenDevices(ctx context.Context, node string) (map[id.ID]map[id.ID]struct{}, error) {
	rows, err := s.db.Pool().QueryContext(ctx,
		"SELECT c.id, p.id FROM calls c LEFT JOIN call_participants p ON p.call_id = c.id AND p.left_at IS NULL "+
			"WHERE c.sfu_node = $1 AND c.ended_at IS NULL", node)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	open := map[id.ID]map[id.ID]struct{}{}
	for rows.Next() {
		var callID id.ID
		var participantID *id.ID
		if err := rows.Scan(&callID, &participantID); err != nil {
			return nil, err
		}
		devices := open[callID]
		if devices == nil {
			devices = map[id.ID]struct{}{}
			open[callID] = devices
		}
		if participantID != nil {
			devices[*participantID] = struct{}{}
		}
	}
	return open, rows.Err()
}

type sfuCallElsewhere struct {
	workspaceID, callID id.ID
	node                string
}

// sfuCallsElsewhere is the open calls on the SFU of another server than node.
func (s *Store) sfuCallsElsewhere(ctx context.Context, node string) ([]sfuCallElsewhere, error) {
	rows, err := s.db.Pool().QueryContext(ctx,
		"SELECT workspace_id, id, sfu_node FROM calls WHERE ended_at IS NULL AND route = 'sfu' "+
			"AND sfu_node IS NOT NULL AND sfu_node <> $1", node)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	var calls []sfuCallElsewhere
	for rows.Next() {
		var call sfuCallElsewhere
		if err := rows.Scan(&call.workspaceID, &call.callID, &call.node); err != nil {
			return nil, err
		}
		calls = append(calls, call)
	}
	return calls, rows.Err()
}

// moveSfuCall moves a call from the stopped SFU of from to the one of to: the devices connect again on the new
// epoch. Nothing happens when another server took it first.
func (s *Store) moveSfuCall(ctx context.Context, workspaceID, callID id.ID, from, to string) (*Written[struct{}], error) {
	tx, err := s.db.WorkspaceTransaction(ctx, workspaceID.String())
	if err != nil {
		return nil, err
	}
	defer tx.Rollback()
	result, err := tx.ExecContext(ctx, "UPDATE calls SET sfu_node = $1, sfu_epoch = sfu_epoch + 1 "+
		"WHERE id = $2 AND sfu_node = $3 AND ended_at IS NULL", to, callID, from)
	if err != nil {
		return nil, err
	}
	e := &events{}
	if moved, err := result.RowsAffected(); err != nil {
		return nil, err
	} else if moved > 0 {
		call, err := loadCallRow(ctx, tx, callID)
		if err != nil {
			return nil, err
		}
		record, err := callRecord(ctx, tx, callID)
		if err != nil {
			return nil, err
		}
		e.conversation(call.conversationID, CallUpdated{Call: record})
	}
	return finish(ctx, tx, e, struct{}{})
}
