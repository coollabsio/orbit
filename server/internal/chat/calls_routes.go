package chat

// calls_routes.go: calls (/chat/conversations/{id}/call, /chat/calls/…; chat_routes/calls.rs). The state of a call
// changes with kept chat events (call.updated, call.ended); rings, ring stops and replaced devices go out after the
// write as unkept signals on the call topic, to every device of each user.

import (
	"context"
	"errors"
	"net/http"
	"time"

	"github.com/coollabsio/orbit/server/internal/calls"
	"github.com/coollabsio/orbit/server/internal/calls/sfu"
	"github.com/coollabsio/orbit/server/internal/httpx"
	"github.com/coollabsio/orbit/server/internal/live/cluster"
	"github.com/coollabsio/orbit/server/internal/platform/config"
	"github.com/coollabsio/orbit/server/internal/platform/id"
	"github.com/coollabsio/orbit/server/internal/platform/timestamp"
)

// CallTopic is the topic of a call's unkept signals on the live socket.
const CallTopic = "call"

func init() {
	extraRoutes = append(extraRoutes, func(r *httpx.Router, h *routes) {
		const ws = "/api/v1/workspaces/{workspace_id}"
		r.Handle("POST "+ws+"/chat/conversations/{conversation_id}/call", h.joinCall)
		r.Handle("GET "+ws+"/chat/calls", h.listCalls)
		r.Handle("POST "+ws+"/chat/calls/{call_id}/leave", h.leaveCall)
		r.Handle("PATCH "+ws+"/chat/calls/{call_id}/participants/{participant_id}", h.updateCallParticipant)
		r.Handle("POST "+ws+"/chat/calls/{call_id}/participants/{participant_id}/heartbeat", h.callHeartbeat)
		r.Handle("POST "+ws+"/chat/calls/{call_id}/signals", h.sendCallSignal)
		r.Handle("GET "+ws+"/chat/calls/{call_id}/signals", h.listCallSignals)
		r.Handle("POST "+ws+"/chat/calls/{call_id}/decline", h.declineCall)
		r.Handle("POST /api/v1/call-rings/{call_id}/decline", h.declineCallRing)
	})
}

type callJoinBody struct {
	// Made by the client for one browser tab or one app; at most 64 characters.
	DeviceID string `json:"device_id"`
	// The caller starts with the camera on.
	Video bool `json:"video" default:""`
	// The call this device was dropped from: it comes back only while that call is open (404 otherwise), and only
	// while no other device of the caller is in a call (409).
	CallID *string `json:"call_id"`
	// With call_id: the user answers that call's ring. It joins only while that call is open (404 otherwise), so a
	// late answer never starts a new call, and moves the user's other devices out of their calls as a join does.
	Answer bool `json:"answer" default:""`
}

// callJoinView is CallJoinView.
type callJoinView struct {
	Call CallRecord `json:"call"`
	// The caller's device in the call.
	ParticipantID id.ID `json:"participant_id"`
	// STUN and TURN servers for RTCPeerConnection, with short-lived credentials.
	IceServers []calls.IceServerView `json:"ice_servers"`
	Limits     calls.LimitsView      `json:"limits"`
}

type callLeaveBody struct {
	ParticipantID string `json:"participant_id"`
}

func (h *routes) joinCall(c *httpx.Ctx) error {
	var body callJoinBody
	if err := c.DecodeJSON(&body); err != nil {
		return err
	}
	k, err := h.enter(c)
	if err != nil {
		return err
	}
	conversationID, err := pathID(c, "conversation_id")
	if err != nil {
		return err
	}
	only, err := optionalBodyID(body.CallID, "call_id")
	if err != nil {
		return err
	}
	if body.Answer && only == nil {
		return problem(invalid("call_id"))
	}
	target := callTarget{call: only, answer: body.Answer}
	database := h.store.db
	settings, err := calls.Load(c.Context(), database)
	if err != nil {
		return problem(err)
	}
	if !settings.Enabled {
		return problem(forbidden("Calls are turned off on this server."))
	}
	// A device of the caller in a call of another workspace leaves that call first, with that workspace's events.
	elsewhere, err := h.store.deviceInOtherWorkspace(c.Context(), k.workspaceID, k.actorID)
	if err != nil {
		return problem(err)
	}
	if target.rejoin() && elsewhere != nil {
		return problem(conflict("You are in a call on another device."))
	}
	if elsewhere != nil {
		left, _, err := publish(c.Context(), h, elsewhere.workspaceID, k.actorID,
			func(ctx context.Context) (*Written[callSignals], error) {
				return h.store.dropOwnDevice(ctx, elsewhere.workspaceID, k.actorID, elsewhere.callID,
					elsewhere.participantID, timestamp.Now())
			})
		if err != nil {
			return problem(err)
		}
		h.sendCallSignals(elsewhere.workspaceID, left.Value, nil)
	}
	nodes := cluster.Of(database)
	policy := JoinPolicy{P2PLimit: settings.P2PLimit, MaxPeople: settings.MaxPeople,
		Relay: settings.Route == config.RouteRelay, Alive: nodes.Alive}
	if sfu.Of(database) != nil {
		policy.SfuServer = nodes.Server()
	}
	written, seq, err := publish(c.Context(), h, k.workspaceID, k.actorID,
		func(ctx context.Context) (*Written[callJoined], error) {
			return h.store.joinCall(ctx, k.workspaceID, k.actorID, conversationID, body.DeviceID, target, policy,
				timestamp.Now())
		})
	if err != nil {
		return problem(err)
	}
	h.sendCallSignals(k.workspaceID, written.Value.signals, nil)
	joined := written.Value
	return c.OK(chatWrite[callJoinView]{
		Result: callJoinView{Call: joined.call, ParticipantID: joined.participantID,
			IceServers: calls.IceServers(settings, h.services.AppKey, k.actorID, uint64(time.Now().Unix())),
			Limits:     calls.LimitsOf(settings)},
		Events: written.EventsFor(k.actorID),
		Seq:    seq,
	})
}

func (h *routes) listCalls(c *httpx.Ctx) error {
	k, err := h.enter(c)
	if err != nil {
		return err
	}
	list, err := h.store.openCalls(c.Context(), k.workspaceID, k.actorID)
	return read(c, list, err)
}

func (h *routes) leaveCall(c *httpx.Ctx) error {
	var body callLeaveBody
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
	participantID, err := bodyID(body.ParticipantID, "participant_id")
	if err != nil {
		return err
	}
	written, seq, err := publish(c.Context(), h, k.workspaceID, k.actorID,
		func(ctx context.Context) (*Written[callSignals], error) {
			return h.store.leaveCall(ctx, k.workspaceID, k.actorID, callID, participantID, timestamp.Now())
		})
	if err != nil {
		return problem(err)
	}
	h.sendCallSignals(k.workspaceID, written.Value, nil)
	if s := sfu.Of(h.store.db); s != nil {
		s.Leave(callID, participantID)
	}
	return c.OK(chatEvents{Events: written.EventsFor(k.actorID), Seq: seq})
}

func (h *routes) updateCallParticipant(c *httpx.Ctx) error {
	var body CallFlags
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
	participantID, err := pathID(c, "participant_id")
	if err != nil {
		return err
	}
	return writeEvents(c, h, k, func(ctx context.Context) (*Written[struct{}], error) {
		return h.store.setCallFlags(ctx, k.workspaceID, k.actorID, callID, participantID, body)
	})
}

func (h *routes) callHeartbeat(c *httpx.Ctx) error {
	k, err := h.enter(c)
	if err != nil {
		return err
	}
	callID, err := pathID(c, "call_id")
	if err != nil {
		return err
	}
	participantID, err := pathID(c, "participant_id")
	if err != nil {
		return err
	}
	if err := h.store.callHeartbeat(c.Context(), k.workspaceID, k.actorID, callID, participantID,
		timestamp.Now()); err != nil {
		return problem(err)
	}
	return c.NoContent()
}

// sendCallSignals sends the rings, ring stops and replaced devices of a call write to every device of each user.
// Rings also go to the invitees' phones and closed browsers (RingCall); each call.ring says whether the user's
// iPhones ring (system), so those phones keep their in-app ring quiet. A write by session gives no ring stop to
// that session's phone: it ended its call screen itself. The pushes run in the background.
func (h *routes) sendCallSignals(workspaceID id.ID, signals callSignals, session *id.ID) {
	database := h.store.db
	if ring := signals.ring; ring != nil {
		go RingCall(context.Background(), database, workspaceID, ring.call, ring.users,
			func(userID id.ID, system bool) {
				h.hub.SignalUser(userID, false, CallTopic, map[string]any{
					"type": "call.ring", "workspace_id": workspaceID, "call": ring.call, "from": ring.call.StartedBy,
					"to": userID, "system": system,
				})
			})
	}
	for _, stop := range signals.ringStop {
		h.hub.SignalUser(stop.user, false, CallTopic, map[string]any{"type": "call.ring.stop", "call_id": stop.call})
		go StopRing(context.Background(), database, workspaceID, stop.call, stop.user, session)
	}
	for _, replaced := range signals.replaced {
		h.hub.SignalUser(replaced.user, false, CallTopic, map[string]any{
			"type": "call.replaced", "call_id": replaced.call, "participant_id": replaced.participant,
		})
	}
}

type callSignalBody struct {
	// The caller's device.
	From string `json:"from"`
	// Another device of the same call.
	To string `json:"to"`
	// description or candidate.
	Kind string `json:"kind"`
	// JSON of an RTCSessionDescriptionInit or an RTCIceCandidateInit; at most 64 KiB.
	Payload string `json:"payload"`
}

type callSignalsQuery struct {
	// The caller's device.
	ParticipantID string `json:"participant_id"`
	// Only signals after this signal id.
	After *string `json:"after"`
}

func (h *routes) sendCallSignal(c *httpx.Ctx) error {
	var body callSignalBody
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
	from, err := bodyID(body.From, "from")
	if err != nil {
		return err
	}
	to, err := bodyID(body.To, "to")
	if err != nil {
		return err
	}
	sent, err := h.store.sendCallSignal(c.Context(), k.workspaceID, k.actorID, callID, from, to, body.Kind,
		body.Payload, timestamp.Now())
	if err != nil {
		return problem(err)
	}
	h.signalDevice(sent.toUser, callID, sent.toParticipant, sent.signal)
	return c.NoContent()
}

// signalDevice sends a call.signal to the user's tabs (the device it is for picks it out). A cluster message must
// stay small: a long signal goes without its payload, and the device reads it.
func (h *routes) signalDevice(userID, callID, participantID id.ID, signal CallSignalRecord) {
	if signal.Payload != nil && len(*signal.Payload) > InlineSignalBytes {
		signal.Payload = nil
	}
	h.hub.SignalUser(userID, false, CallTopic, map[string]any{
		"type": "call.signal", "call_id": callID, "to": participantID, "signal": signal,
	})
}

func (h *routes) listCallSignals(c *httpx.Ctx) error {
	var query callSignalsQuery
	if err := c.DecodeQuery(&query); err != nil {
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
	participantID, err := bodyID(query.ParticipantID, "participant_id")
	if err != nil {
		return err
	}
	after, err := optionalBodyID(query.After, "after")
	if err != nil {
		return err
	}
	list, err := h.store.callSignals(c.Context(), k.workspaceID, k.actorID, callID, participantID, after)
	return read(c, list, err)
}

func (h *routes) declineCall(c *httpx.Ctx) error {
	k, err := h.enter(c)
	if err != nil {
		return err
	}
	callID, err := pathID(c, "call_id")
	if err != nil {
		return err
	}
	written, seq, err := publish(c.Context(), h, k.workspaceID, k.actorID,
		func(ctx context.Context) (*Written[callSignals], error) {
			return h.store.declineCall(ctx, k.workspaceID, k.actorID, callID, timestamp.Now())
		})
	if err != nil {
		return problem(err)
	}
	session := k.sessionID
	h.sendCallSignals(k.workspaceID, written.Value, &session)
	return c.OK(chatEvents{Events: written.EventsFor(k.actorID), Seq: seq})
}

type ringDeclineBody struct {
	// Whose ring the token declines.
	UserID string `json:"user_id"`
	// The decline_token of the ring push.
	Token string `json:"token"`
}

// declineCallRing: an Android phone declines a ring from its call screen while the app does not run, so without a
// session; the ring push gave it a token for that user and call. 204 also when the ring was already over.
func (h *routes) declineCallRing(c *httpx.Ctx) error {
	var body ringDeclineBody
	if err := c.DecodeJSON(&body); err != nil {
		return err
	}
	refused := httpx.NewError(http.StatusForbidden, "invalid_token", "Invalid token",
		"This token does not decline this ring.")
	callID, callErr := id.Parse(c.Path("call_id"))
	userID, userErr := id.Parse(body.UserID)
	if callErr != nil || userErr != nil {
		return refused
	}
	database := h.store.db
	if !CheckRingToken(database, callID, userID, body.Token) {
		return refused
	}
	workspaceID, err := h.store.callWorkspace(c.Context(), callID)
	if errors.Is(err, ErrNotFound) {
		return httpx.NewError(http.StatusNotFound, "not_found", "Not found", "The call does not exist.")
	}
	if err != nil {
		return httpx.Internal(err)
	}
	written, _, err := publish(c.Context(), h, workspaceID, userID,
		func(ctx context.Context) (*Written[callSignals], error) {
			return h.store.declineCall(ctx, workspaceID, userID, callID, timestamp.Now())
		})
	var forbiddenErr *ForbiddenError
	switch {
	// The call ended, or the user left the conversation meanwhile: nothing rings any more.
	case errors.Is(err, ErrNotFound), errors.As(err, &forbiddenErr):
	case err != nil:
		return httpx.Internal(err)
	default:
		h.sendCallSignals(workspaceID, written.Value, nil)
	}
	return c.NoContent()
}
