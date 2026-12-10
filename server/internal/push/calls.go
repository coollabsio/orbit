package push

// calls.go: the rings of DM calls. A ring goes to the invitee's iPhones as a VoIP push (CallKit), to their Android
// phones whose app rings as an FCM data message (the system call screen), and to their browsers as a Web Push when
// no tab of theirs is active in the call's workspace. Its end goes to the same places.

import (
	"context"
	"crypto/hmac"
	"crypto/sha256"
	"crypto/subtle"
	"database/sql"
	"encoding/base64"
	"errors"
	"fmt"
	"log/slog"
	"strings"
	"sync"

	"github.com/coollabsio/orbit/server/internal/chat"
	"github.com/coollabsio/orbit/server/internal/platform/db"
	"github.com/coollabsio/orbit/server/internal/platform/id"
	"github.com/coollabsio/orbit/server/internal/platform/jsonx"
	"github.com/coollabsio/orbit/server/internal/platform/timestamp"
)

const (
	// How long before the ring's end the phones count as having ended it themselves.
	ringSlackMillis = 1_000
	// How long APNs, FCM and the browsers keep the end of a ring for a device they cannot reach.
	ringEndSeconds = 30
)

// CallPushKind is a ring or its end.
type CallPushKind string

const (
	CallRing CallPushKind = "ring"
	CallEnd  CallPushKind = "end"
)

// RingEnd is why a ring stopped for a user.
type RingEnd string

const (
	// RingAnswered: they joined on another device.
	RingAnswered RingEnd = "answered"
	// RingDeclined: they declined on another device.
	RingDeclined RingEnd = "declined"
	// RingEnded: the caller left, or the call ended.
	RingEnded RingEnd = "ended"
)

// CallPush is a ring of a DM call, or its end, as a VoIP push, an FCM message and a Web Push carry it.
type CallPush struct {
	Kind           CallPushKind `json:"kind"`
	CallID         id.ID        `json:"call_id"`
	WorkspaceID    id.ID        `json:"workspace_id"`
	ConversationID id.ID        `json:"conversation_id"`
	// Who calls.
	Caller string `json:"caller"`
	// What the call screen shows: the caller in a DM, the others in a group DM ("Dana, Ali and 2 more").
	Title string `json:"title"`
	// The caller has the camera on.
	Video bool `json:"video"`
	// When the ring stops by itself (milliseconds).
	RingUntil int64 `json:"ring_until"`
	// Why an end stopped the ring (the phone's Recents show it); absent on a ring.
	Reason *RingEnd `json:"reason,omitempty"`
	// Where an Android phone declines the ring without the app's session (its app may not be running), and the
	// token that allows it (Service.DeclineToken); absent on an end and without an app key.
	DeclineURL *string `json:"decline_url,omitempty"`
	// Whose ring the token declines (the user the push goes to).
	DeclineUser  *id.ID  `json:"decline_user,omitempty"`
	DeclineToken *string `json:"decline_token,omitempty"`
}

// RingPlan is a ring to one user, decided (Service.PlanRing) and not sent yet.
type RingPlan struct {
	userID   id.ID
	push     CallPush
	phones   []ApnsDevice
	androids []FcmDevice
	web      bool
}

// System is whether the user's phones ring with the system call screen (CallKit, Core-Telecom): their in-app ring
// stays quiet.
func (p *RingPlan) System() bool { return len(p.phones) > 0 || len(p.androids) > 0 }

// callDecline is what an Android ring needs to be declined without a session: the public origin and the key of the
// tokens.
type callDecline struct {
	origin string
	key    [32]byte
}

// apnsCallMessage is the VoIP push of a ring or of its end. The phone reports each one to CallKit before anything
// else, so a ring expires with the ring, and an end soon after.
func apnsCallMessage(push CallPush) ApnsMessage {
	payload, _ := jsonx.Marshal(map[string]any{"aps": map[string]any{}, "orbit": push})
	expiresAt := push.RingUntil / 1000
	if push.Kind == CallEnd {
		expiresAt = timestamp.Now().Int64()/1000 + ringEndSeconds
	}
	return ApnsMessage{Payload: payload, PushType: ApnsVoip, ExpiresAt: &expiresAt}
}

// keptSeconds is how long a push service keeps a ring (while it rings, at least a second) or its end.
func keptSeconds(push CallPush) int64 {
	if push.Kind == CallEnd {
		return ringEndSeconds
	}
	return max((push.RingUntil-timestamp.Now().Int64())/1000, 1)
}

// fcmCallMessage is the data message of a ring or of its end. The app's own FCM service reads orbit_call before
// any JavaScript runs and shows the system call screen.
func fcmCallMessage(push CallPush) FcmMessage {
	encoded, _ := jsonx.Marshal(push)
	return FcmMessage{Message: map[string]any{
		"data":    map[string]any{"orbit_call": string(encoded)},
		"android": map[string]any{"priority": "high", "ttl": fmt.Sprintf("%ds", keptSeconds(push))},
	}}
}

// webCallPayload is the Web Push of a ring (call) or of its end (call.end): the service worker shows a notification
// with Answer and Decline, or closes it (same tag).
func webCallPayload(push CallPush) map[string]any {
	kind, body := "call", "Voice call · Orbit"
	if push.Kind == CallEnd {
		kind = "call.end"
	}
	if push.Video {
		body = "Video call · Orbit"
	}
	return map[string]any{
		"kind":   kind,
		"title":  push.Title + " is calling",
		"caller": push.Title,
		"body":   body,
		"tag":    "call:" + push.CallID.String(),
		// The call's workspace: the browser may show another one.
		"url": "/chat/" + push.ConversationID.String() + "?call=" + push.CallID.String() + "&workspace=" +
			push.WorkspaceID.String(),
		"call_id":      push.CallID,
		"workspace_id": push.WorkspaceID,
		"ring_until":   push.RingUntil,
	}
}

// SetCallDecline lets Android rings carry a decline URL on origin and a token made with appKey; the first one set
// stays.
func (s *Service) SetCallDecline(origin string, appKey [32]byte) {
	s.mu.Lock()
	defer s.mu.Unlock()
	if s.decline == nil {
		s.decline = &callDecline{origin: strings.TrimRight(origin, "/"), key: appKey}
	}
}

func (s *Service) callDecline() *callDecline {
	s.mu.Lock()
	defer s.mu.Unlock()
	return s.decline
}

// DeclineToken is the token that declines userID's ring of callID without a session (base64url HMAC-SHA256 under
// the app key); ok is false without an app key.
func (s *Service) DeclineToken(callID, userID id.ID) (string, bool) {
	decline := s.callDecline()
	if decline == nil {
		return "", false
	}
	mac := hmac.New(sha256.New, decline.key[:])
	mac.Write([]byte("call-decline\x00" + callID.String() + "\x00" + userID.String()))
	return base64.RawURLEncoding.EncodeToString(mac.Sum(nil)), true
}

// CheckDeclineToken is whether token declines userID's ring of callID (compared in constant time).
func (s *Service) CheckDeclineToken(callID, userID id.ID, token string) bool {
	expected, ok := s.DeclineToken(callID, userID)
	return ok && subtle.ConstantTimeCompare([]byte(expected), []byte(token)) == 1
}

// PlanRing decides at once what a ring sends to userID (the in-app ring needs RingPlan.System); nil when they
// turned calls off or set "do not disturb". iPhones and ringing Android phones always ring (every device rings);
// browsers only when the user is not active in the call's workspace. What goes out is noted on the invite first, so
// the ring's end goes to the same places even while the ring is still on its way.
func (s *Service) PlanRing(ctx context.Context, userID id.ID, push CallPush) (*RingPlan, error) {
	wanted, err := s.wanted(ctx, userID, Calls)
	if err != nil || !wanted {
		return nil, err
	}
	phones, err := s.phones(ctx, "apns_voip_devices", userID, nil)
	if err != nil {
		return nil, err
	}
	androids, err := s.ringingAndroids(ctx, userID, nil)
	if err != nil {
		return nil, err
	}
	plan := &RingPlan{userID: userID, push: push, phones: phones, androids: androids,
		web: !s.hub.UserActiveIn(push.WorkspaceID, userID)}
	if _, err := s.database.Pool().ExecContext(ctx,
		"UPDATE call_invites SET voip_rang = $1, web_rang = $2 WHERE call_id = $3 AND user_id = $4",
		flag(plan.System()), flag(plan.web), push.CallID, userID); err != nil {
		return nil, err
	}
	return plan, nil
}

// SendRing sends a ring that PlanRing decided.
func (s *Service) SendRing(ctx context.Context, plan *RingPlan) error {
	return s.sendCall(ctx, plan.userID, plan.phones, plan.androids, plan.push, plan.web)
}

// CallRing is PlanRing and SendRing: it returns whether the user's phones ring.
func (s *Service) CallRing(ctx context.Context, userID id.ID, push CallPush) (bool, error) {
	plan, err := s.PlanRing(ctx, userID, push)
	if err != nil || plan == nil {
		return false, err
	}
	return plan.System(), s.SendRing(ctx, plan)
}

// CallRingStop: the ring of userID stopped (answered, declined, the caller left), so the phones and browsers it
// went to end it; the reason comes from the invite. Not the phone of exceptSession, which ended it, and no phone
// once the ring's time is over: each ended its call screen itself, and an end for a call a phone no longer shows
// would flash a new one.
func (s *Service) CallRingStop(ctx context.Context, userID, workspaceID, callID id.ID, exceptSession *id.ID) error {
	var conversationID id.ID
	var startedAt int64
	var voipRang, webRang int64
	var state *string
	err := s.database.Pool().QueryRowContext(ctx,
		"SELECT calls.conversation_id, calls.started_at, COALESCE(invites.voip_rang, 0) AS voip_rang, "+
			"COALESCE(invites.web_rang, 0) AS web_rang, invites.state FROM calls "+
			"LEFT JOIN call_invites AS invites ON invites.call_id = calls.id AND invites.user_id = $2 "+
			"WHERE calls.id = $1", callID, userID).Scan(&conversationID, &startedAt, &voipRang, &webRang, &state)
	if errors.Is(err, sql.ErrNoRows) {
		return nil
	}
	if err != nil {
		return err
	}
	ringUntil := startedAt + chat.RingMillis
	// The phones' own timers end the ring a moment before the server's sweep sees it.
	ringing := timestamp.Now().Int64() < ringUntil-ringSlackMillis
	var phones []ApnsDevice
	var androids []FcmDevice
	if voipRang == 1 && ringing {
		if phones, err = s.phones(ctx, "apns_voip_devices", userID, exceptSession); err != nil {
			return err
		}
		if androids, err = s.ringingAndroids(ctx, userID, exceptSession); err != nil {
			return err
		}
	}
	reason := RingEnded
	if state != nil {
		switch *state {
		case "joined":
			reason = RingAnswered
		case "declined":
			reason = RingDeclined
		}
	}
	end := CallPush{Kind: CallEnd, CallID: callID, WorkspaceID: workspaceID, ConversationID: conversationID,
		RingUntil: ringUntil, Reason: &reason}
	return s.sendCall(ctx, userID, phones, androids, end, webRang == 1)
}

// sendCall sends a ring or its end to the phones, and to the user's browsers when web is set.
func (s *Service) sendCall(ctx context.Context, userID id.ID, phones []ApnsDevice, androids []FcmDevice,
	push CallPush, web bool) error {
	var errs [3]error
	var wg sync.WaitGroup
	wg.Go(func() { _, errs[0] = s.sendToPhones(ctx, "apns_voip_devices", phones, apnsCallMessage(push)) })
	wg.Go(func() { _, errs[1] = s.sendFcm(ctx, androids, fcmCallMessage(push)) })
	if web {
		wg.Go(func() {
			payload, _ := jsonx.Marshal(webCallPayload(push))
			// A ring is kept only while it rings; its end a moment.
			_, errs[2] = s.deliverWebPayload(ctx, userID, payload,
				Delivery{TTLSeconds: int(keptSeconds(push)), Urgent: true})
		})
	}
	wg.Wait()
	return errors.Join(errs[:]...)
}

// CallPushes is the ring push of call for each of users, from the database: the caller's name, the title each
// invitee sees (the other members of the DM), and whether the caller has the camera on.
func (s *Service) CallPushes(ctx context.Context, workspaceID id.ID, call chat.CallRecord,
	users []id.ID) (map[id.ID]CallPush, error) {
	rows, err := s.database.Pool().QueryContext(ctx,
		"SELECT users.id, users.display_name FROM chat_members AS members "+
			"JOIN users ON users.id = members.user_id WHERE members.conversation_id = $1 "+
			"ORDER BY users.display_name, users.id", call.ConversationID)
	if err != nil {
		return nil, err
	}
	type member struct {
		id   id.ID
		name string
	}
	var members []member
	for rows.Next() {
		var m member
		if err := rows.Scan(&m.id, &m.name); err != nil {
			rows.Close()
			return nil, err
		}
		members = append(members, m)
	}
	rows.Close()
	if err := rows.Err(); err != nil {
		return nil, err
	}
	caller := "Someone"
	for _, m := range members {
		if m.id == call.StartedBy {
			caller = m.name
			break
		}
	}
	video := false
	for _, p := range call.Participants {
		if p.UserID == call.StartedBy && p.Camera {
			video = true
		}
	}
	decline := s.callDecline()
	pushes := make(map[id.ID]CallPush, len(users))
	for _, userID := range users {
		// The caller first, then the others in name order.
		others := []string{caller}
		for _, m := range members {
			if m.id != userID && m.id != call.StartedBy {
				others = append(others, m.name)
			}
		}
		title := caller
		switch count := len(others); {
		case count == 2:
			title = strings.Join(others, " and ")
		case count > 2:
			title = fmt.Sprintf("%s and %d more", strings.Join(others[:2], ", "), count-2)
		}
		push := CallPush{
			Kind: CallRing, CallID: call.ID, WorkspaceID: workspaceID, ConversationID: call.ConversationID,
			Caller: caller, Title: short(title, titleChars), Video: video, RingUntil: call.StartedAt + chat.RingMillis,
			DeclineUser: &userID,
		}
		if decline != nil {
			url := decline.origin + "/api/v1/call-rings/" + call.ID.String() + "/decline"
			push.DeclineURL = &url
		}
		if token, ok := s.DeclineToken(call.ID, userID); ok {
			push.DeclineToken = &token
		}
		pushes[userID] = push
	}
	return pushes, nil
}

// RingCall is chat.RingCall: it plans each invitee's ring, calls ring for each (the app's own ring first), then
// sends the pushes.
func (s *Service) RingCall(ctx context.Context, workspaceID id.ID, call chat.CallRecord, users []id.ID,
	ring func(userID id.ID, system bool)) {
	pushes, err := s.CallPushes(ctx, workspaceID, call, users)
	if err != nil {
		slog.Warn("call ring pushes", "error", err.Error())
	}
	var plans []*RingPlan
	for _, userID := range users {
		var plan *RingPlan
		if push, ok := pushes[userID]; ok {
			if plan, err = s.PlanRing(ctx, userID, push); err != nil {
				slog.Warn("call ring push", "error", err.Error())
				plan = nil
			}
		}
		ring(userID, plan != nil && plan.System())
		if plan != nil {
			plans = append(plans, plan)
		}
	}
	results := sendAll(len(plans), func(i int) error { return s.SendRing(ctx, plans[i]) })
	for _, err := range results {
		if err != nil {
			slog.Warn("call ring push", "error", err.Error())
		}
	}
}

// HookCalls sets the chat hooks of call rings to the push service of each database.
func HookCalls() {
	chat.RingCall = func(ctx context.Context, database *db.Database, workspaceID id.ID, call chat.CallRecord,
		invitees []id.ID, ring func(userID id.ID, system bool)) {
		Of(database).RingCall(ctx, workspaceID, call, invitees, ring)
	}
	chat.StopRing = func(ctx context.Context, database *db.Database, workspaceID, callID, userID id.ID,
		exceptSession *id.ID) {
		if err := Of(database).CallRingStop(ctx, userID, workspaceID, callID, exceptSession); err != nil {
			slog.Warn("call ring stop push", "error", err.Error())
		}
	}
	chat.CheckRingToken = func(database *db.Database, callID, userID id.ID, token string) bool {
		return Of(database).CheckDeclineToken(callID, userID, token)
	}
}
