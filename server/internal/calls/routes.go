package calls

import (
	"errors"
	"net/http"
	"net/netip"
	"strconv"
	"time"

	"github.com/coollabsio/orbit/server/internal/calls/sfu"
	"github.com/coollabsio/orbit/server/internal/calls/turn"
	"github.com/coollabsio/orbit/server/internal/httpx"
	"github.com/coollabsio/orbit/server/internal/identity"
	"github.com/coollabsio/orbit/server/internal/platform/config"
	"github.com/coollabsio/orbit/server/internal/platform/db"
	"github.com/coollabsio/orbit/server/internal/platform/id"
	"github.com/coollabsio/orbit/server/internal/platform/timestamp"
	"github.com/coollabsio/orbit/server/internal/session"
)

// Admin → Calls (/admin/settings/calls, /admin/calls/ice-test): the root user reads and changes the call settings,
// sees the open calls, and tests TURN from the browser.

type routes struct {
	auth     *session.Authenticator
	identity *identity.Store
	db       *db.Database
	appKey   *[32]byte
}

// Register adds the Admin → Calls routes. appKey is nil without ORBIT_APP_KEY.
func Register(r *httpx.Router, auth *session.Authenticator, database *db.Database, appKey *[32]byte) {
	h := &routes{auth: auth, identity: identity.NewStore(database), db: database, appKey: appKey}
	r.Handle("GET /api/v1/admin/settings/calls", h.get)
	r.Handle("PUT /api/v1/admin/settings/calls", h.save)
	r.Handle("GET /api/v1/admin/calls/ice-test", h.iceTest)
}

// SettingsView is CallSettingsView.
type SettingsView struct {
	Enabled bool `json:"enabled"`
	// 2 to 6 devices in a peer-to-peer call.
	P2PLimit uint8 `json:"p2p_limit"`
	// p2p, or relay: every call through Orbit's SFU.
	Route config.CallRoute `json:"route"`
	// 2 to 100 devices in a call through the SFU.
	MaxPeople uint8 `json:"max_people"`
	// The UDP port of the SFU (ORBIT_CALLS_SFU_PORT).
	SfuPort uint16 `json:"sfu_port"`
	// Orbit's SFU runs on this server. Without it every call stays peer to peer, whatever the route.
	SfuRunning bool            `json:"sfu_running"`
	TurnMode   config.TurnMode `json:"turn_mode"`
	TurnURLs   []string        `json:"turn_urls"`
	// An external TURN secret is saved; it is never sent back.
	TurnSecretSet   bool   `json:"turn_secret_set"`
	CameraMaxKbps   uint32 `json:"camera_max_kbps"`
	ScreenMaxHeight uint32 `json:"screen_max_height"`
	ScreenMaxFps    uint32 `json:"screen_max_fps"`
	// The address devices reach the built-in TURN server at: ORBIT_CALLS_PUBLIC_IP, or the default route's.
	PublicIP *string `json:"public_ip"`
	// That address is private: devices outside this network cannot reach TURN.
	PublicIPPrivate bool `json:"public_ip_private"`
	// The address came from ORBIT_CALLS_PUBLIC_IP.
	PublicIPSet bool   `json:"public_ip_set"`
	TurnPort    uint16 `json:"turn_port"`
	// The UDP relay ports, as first-last.
	RelayPorts string `json:"relay_ports"`
	// The fields an ORBIT_CALLS_* variable sets; changing one gives 409 set_by_environment.
	Locked []string `json:"locked"`
	// The open calls of every workspace.
	Active []ActiveCallView `json:"active"`
}

// ActiveCallView is one open call in Admin → Calls.
type ActiveCallView struct {
	CallID        id.ID  `json:"call_id"`
	WorkspaceName string `json:"workspace_name"`
	// The channel name; empty for a DM.
	ConversationName string `json:"conversation_name"`
	// public, private or dm.
	ConversationKind string `json:"conversation_kind"`
	Participants     int64  `json:"participants"`
	Route            string `json:"route"`
	StartedAt        int64  `json:"started_at"`
}

type settingsBody struct {
	Enabled   *bool             `json:"enabled"`
	P2PLimit  *uint8            `json:"p2p_limit"`
	Route     *config.CallRoute `json:"route"`
	MaxPeople *uint8            `json:"max_people"`
	TurnMode  *config.TurnMode  `json:"turn_mode"`
	TurnURLs  *[]string         `json:"turn_urls"`
	// A new external TURN secret; leave it out to keep the saved one.
	TurnSecret    *string `json:"turn_secret"`
	CameraMaxKbps *uint32 `json:"camera_max_kbps"`
	// 720, 1080, 1440 or 2160.
	ScreenMaxHeight *uint32 `json:"screen_max_height"`
	ScreenMaxFps    *uint32 `json:"screen_max_fps"`
}

func (h *routes) get(c *httpx.Ctx) error {
	if _, err := h.requireRoot(c); err != nil {
		return err
	}
	view, err := h.view(c)
	if err != nil {
		return err
	}
	return c.OK(view)
}

func (h *routes) save(c *httpx.Ctx) error {
	var body settingsBody
	if err := c.DecodeJSON(&body); err != nil {
		return err
	}
	actor, err := h.requireRoot(c)
	if err != nil {
		return err
	}
	if h.appKey == nil {
		return httpx.NewError(http.StatusConflict, "app_key_missing", "App key missing",
			"Set ORBIT_APP_KEY to save call settings.")
	}
	input := SettingsInput{Enabled: body.Enabled, P2PLimit: body.P2PLimit, Route: body.Route,
		MaxPeople: body.MaxPeople, TurnMode: body.TurnMode, TurnSecret: body.TurnSecret,
		CameraMaxKbps: body.CameraMaxKbps, ScreenMaxHeight: body.ScreenMaxHeight, ScreenMaxFps: body.ScreenMaxFps}
	if body.TurnURLs != nil {
		input.TurnURLs = append([]string{}, *body.TurnURLs...)
	}
	err = Save(c.Context(), h.db, h.appKey, actor, input, c.RequestID(), timestamp.Now())
	var invalid *InvalidSettingsError
	var locked *LockedError
	switch {
	case errors.As(err, &invalid):
		return httpx.NewError(http.StatusUnprocessableEntity, "invalid_call_settings", "Invalid call settings",
			invalid.Detail)
	case errors.As(err, &locked):
		return httpx.NewError(http.StatusConflict, "set_by_environment", "Set by the environment",
			variable(locked.Field)+" sets this on the server. Change the environment variable and restart Orbit.")
	case err != nil:
		return httpx.Internal(err)
	}
	view, err := h.view(c)
	if err != nil {
		return err
	}
	return c.OK(view)
}

// iceTest is the STUN and TURN servers a device of the root user gets now: Admin tests them with a relay-only
// connection.
func (h *routes) iceTest(c *httpx.Ctx) error {
	actor, err := h.requireRoot(c)
	if err != nil {
		return err
	}
	settings, err := Load(c.Context(), h.db)
	if err != nil {
		return httpx.Internal(err)
	}
	return c.OK(IceServers(settings, h.appKey, actor, uint64(time.Now().Unix())))
}

func (h *routes) view(c *httpx.Ctx) (SettingsView, error) {
	ctx := c.Context()
	settings, err := Load(ctx, h.db)
	if err != nil {
		return SettingsView{}, httpx.Internal(err)
	}
	rows, err := h.db.Pool().QueryContext(ctx, "SELECT c.id, w.name AS workspace_name, v.name AS conversation_name, "+
		"v.kind AS conversation_kind, c.route, c.started_at, CAST((SELECT COUNT(*) FROM call_participants p "+
		"WHERE p.call_id = c.id AND p.left_at IS NULL) AS BIGINT) AS participants FROM calls c "+
		"JOIN workspaces w ON w.id = c.workspace_id JOIN chat_conversations v ON v.id = c.conversation_id "+
		"WHERE c.ended_at IS NULL ORDER BY c.started_at")
	if err != nil {
		return SettingsView{}, httpx.Internal(err)
	}
	defer rows.Close()
	active := []ActiveCallView{}
	for rows.Next() {
		var call ActiveCallView
		if err := rows.Scan(&call.CallID, &call.WorkspaceName, &call.ConversationName, &call.ConversationKind,
			&call.Route, &call.StartedAt, &call.Participants); err != nil {
			return SettingsView{}, httpx.Internal(err)
		}
		active = append(active, call)
	}
	if err := rows.Err(); err != nil {
		return SettingsView{}, httpx.Internal(err)
	}
	publicIP := settings.PublicIP
	if !publicIP.IsValid() {
		publicIP, _ = turn.DetectPublicIP()
	}
	var shown *string
	if publicIP.IsValid() {
		text := addrString(publicIP)
		shown = &text
	}
	return SettingsView{
		Enabled: settings.Enabled, P2PLimit: settings.P2PLimit, Route: settings.Route, MaxPeople: settings.MaxPeople,
		SfuPort: settings.SfuPort, SfuRunning: sfu.Of(h.db) != nil, TurnMode: settings.TurnMode,
		TurnURLs: settings.TurnURLs, TurnSecretSet: settings.TurnSecret != nil,
		CameraMaxKbps: settings.CameraMaxKbps, ScreenMaxHeight: settings.ScreenMaxHeight,
		ScreenMaxFps: settings.ScreenMaxFps, PublicIP: shown,
		PublicIPPrivate: publicIP.IsValid() && turn.IsPrivate(publicIP), PublicIPSet: settings.PublicIP.IsValid(),
		TurnPort:   settings.TurnPort,
		RelayPorts: strconv.Itoa(int(settings.RelayPorts[0])) + "-" + strconv.Itoa(int(settings.RelayPorts[1])),
		Locked:     settings.Locked, Active: active,
	}, nil
}

// addrString is Rust's IpAddr Display: a v4-mapped address keeps its ::ffff: form.
func addrString(ip netip.Addr) string { return ip.String() }

// requireRoot: a session (401), then the root user (installation admin, 403).
func (h *routes) requireRoot(c *httpx.Ctx) (id.ID, error) {
	s, err := h.auth.Require(c)
	if err != nil {
		return id.ID{}, err
	}
	admin, err := h.identity.IsInstallationAdmin(c.Context(), s.User.ID)
	if err != nil {
		return id.ID{}, httpx.Internal(err)
	}
	if !admin {
		return id.ID{}, httpx.NewError(http.StatusForbidden, "forbidden", "Forbidden",
			"Only the root user can change call settings.")
	}
	return s.User.ID, nil
}

func variable(field string) string {
	switch field {
	case "enabled":
		return "ORBIT_CALLS_ENABLED"
	case "p2p_limit":
		return "ORBIT_CALLS_P2P_LIMIT"
	case "route":
		return "ORBIT_CALLS_ROUTE"
	case "max_people":
		return "ORBIT_CALLS_MAX_PEOPLE"
	case "turn_mode":
		return "ORBIT_CALLS_TURN"
	case "turn_urls":
		return "ORBIT_CALLS_TURN_URLS"
	}
	return "ORBIT_CALLS_TURN_SECRET"
}
