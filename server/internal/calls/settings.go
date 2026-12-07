// Package calls holds the call settings of the instance, the STUN and TURN servers that devices get, and
// Admin → Calls. The call store and routes are in package chat; the media path is in calls/sfu and calls/turn.
package calls

import (
	"context"
	"database/sql"
	"errors"
	"net/netip"
	"slices"
	"strings"

	"github.com/coollabsio/orbit/server/internal/audit"
	"github.com/coollabsio/orbit/server/internal/instance"
	"github.com/coollabsio/orbit/server/internal/platform/config"
	"github.com/coollabsio/orbit/server/internal/platform/db"
	"github.com/coollabsio/orbit/server/internal/platform/id"
	"github.com/coollabsio/orbit/server/internal/platform/secretbox"
	"github.com/coollabsio/orbit/server/internal/platform/timestamp"
)

const (
	DefaultTurnPort = 3478
	DefaultSfuPort  = 3479
)

// DefaultRelayPorts are the UDP ports of TURN relays, first and last.
var DefaultRelayPorts = [2]uint16{49160, 49359}

// ScreenHeights are the screen heights Admin offers for a screen share.
var ScreenHeights = []uint32{720, 1080, 1440, 2160}

// Settings are the call settings: saved in Admin → Calls (instance_settings.calls_*), and replaced by ORBIT_CALLS_*
// variables when they are set. The public IP and the ports only come from the environment, because Docker and the
// firewall must match them.
type Settings struct {
	Enabled bool
	// Devices in a peer-to-peer call; a larger call moves to the SFU.
	P2PLimit uint8
	Route    config.CallRoute
	// Devices in a call through the SFU.
	MaxPeople uint8
	// The UDP port of the SFU (only from ORBIT_CALLS_SFU_PORT).
	SfuPort uint16
	// ORBIT_CALLS_SFU=false runs no SFU: calls stay peer to peer.
	SfuEnabled bool
	TurnMode   config.TurnMode
	TurnURLs   []string
	// The external TURN server's shared secret, encrypted under the app key (nil: none).
	TurnSecret      []byte
	CameraMaxKbps   uint32
	ScreenMaxHeight uint32
	ScreenMaxFps    uint32
	// From ORBIT_CALLS_PUBLIC_IP (the zero Addr when not set); the TURN server finds one itself then.
	PublicIP     netip.Addr
	TurnPort     uint16
	RelayPorts   [2]uint16
	AllowPrivate bool
	// The fields that a variable sets, which Admin cannot change.
	Locked []string
}

// SettingsInput is a change in Admin → Calls; nil keeps the value.
type SettingsInput struct {
	Enabled   *bool
	P2PLimit  *uint8
	Route     *config.CallRoute
	MaxPeople *uint8
	TurnMode  *config.TurnMode
	TurnURLs  []string // nil keeps them
	// The plain secret; encrypted before it is saved.
	TurnSecret      *string
	CameraMaxKbps   *uint32
	ScreenMaxHeight *uint32
	ScreenMaxFps    *uint32
}

// InvalidSettingsError is a change Admin refuses (422).
type InvalidSettingsError struct{ Detail string }

func (e *InvalidSettingsError) Error() string { return e.Detail }

// LockedError: the field's ORBIT_CALLS_* variable is set (409).
type LockedError struct{ Field string }

func (e *LockedError) Error() string { return e.Field + " is set by the environment" }

// Load reads the saved settings with the environment's on top.
func Load(ctx context.Context, database *db.Database) (Settings, error) {
	var (
		enabled, p2pLimit, maxPeople, cameraKbps, screenHeight, screenFps int64
		route, turnMode                                                   string
		turnURLs                                                          sql.NullString
		turnSecret                                                        []byte
	)
	err := database.Pool().QueryRowContext(ctx, "SELECT calls_enabled, calls_p2p_limit, calls_route, calls_max_people, "+
		"calls_turn_mode, calls_turn_urls, calls_turn_secret, calls_camera_max_kbps, calls_screen_max_height, "+
		"calls_screen_max_fps FROM instance_settings WHERE id = 1").Scan(&enabled, &p2pLimit, &route, &maxPeople,
		&turnMode, &turnURLs, &turnSecret, &cameraKbps, &screenHeight, &screenFps)
	if err != nil {
		return Settings{}, err
	}
	environment := instance.EnvironmentOf(database)
	env := environment.Config.Calls
	s := Settings{Locked: []string{}}
	lock := func(set bool, name string) {
		if set {
			s.Locked = append(s.Locked, name)
		}
	}
	lock(env.Enabled != nil, "enabled")
	lock(env.P2PLimit != nil, "p2p_limit")
	lock(env.Route != nil, "route")
	lock(env.MaxPeople != nil, "max_people")
	lock(env.TurnMode != nil, "turn_mode")
	lock(env.TurnURLs != nil, "turn_urls")
	lock(environment.CallsTurnSecret != nil, "turn_secret")
	number := func(value int64, fallback uint32) uint32 {
		if value < 0 || value > 1<<32-1 {
			return fallback
		}
		return uint32(value)
	}
	ranged := func(value int64, min, max int64, fallback uint8) uint8 {
		if value < min || value > max {
			return fallback
		}
		return uint8(value)
	}

	s.Enabled = enabled == 1
	if env.Enabled != nil {
		s.Enabled = *env.Enabled
	}
	s.P2PLimit = ranged(p2pLimit, 2, 6, 4)
	if env.P2PLimit != nil {
		s.P2PLimit = *env.P2PLimit
	}
	s.Route = config.RouteP2P
	if parsed, ok := config.ParseCallRoute(route); ok {
		s.Route = parsed
	}
	if env.Route != nil {
		s.Route = *env.Route
	}
	s.MaxPeople = ranged(maxPeople, 2, 100, 25)
	if env.MaxPeople != nil {
		s.MaxPeople = *env.MaxPeople
	}
	s.SfuPort = DefaultSfuPort
	if env.SfuPort != nil {
		s.SfuPort = *env.SfuPort
	}
	s.SfuEnabled = env.Sfu == nil || *env.Sfu
	s.TurnMode = config.TurnBuiltin
	if parsed, ok := config.ParseTurnMode(turnMode); ok {
		s.TurnMode = parsed
	}
	if env.TurnMode != nil {
		s.TurnMode = *env.TurnMode
	}
	s.TurnURLs = []string{}
	if env.TurnURLs != nil {
		s.TurnURLs = slices.Clone(env.TurnURLs)
	} else if turnURLs.Valid {
		s.TurnURLs = splitURLs(turnURLs.String)
	}
	s.TurnSecret = turnSecret
	if environment.CallsTurnSecret != nil {
		s.TurnSecret = environment.CallsTurnSecret
	}
	s.CameraMaxKbps = number(cameraKbps, 2500)
	s.ScreenMaxHeight = number(screenHeight, 1440)
	s.ScreenMaxFps = number(screenFps, 30)
	if env.PublicIP != nil {
		s.PublicIP = *env.PublicIP
	}
	s.TurnPort = DefaultTurnPort
	if env.TurnPort != nil {
		s.TurnPort = *env.TurnPort
	}
	s.RelayPorts = DefaultRelayPorts
	if env.RelayPorts != nil {
		s.RelayPorts = *env.RelayPorts
	}
	s.AllowPrivate = env.AllowPrivate != nil && *env.AllowPrivate
	return s, nil
}

// Save saves a change from Admin → Calls, with an audit row.
func Save(ctx context.Context, database *db.Database, appKey *[32]byte, actorID id.ID, input SettingsInput,
	requestID string, now timestamp.Millis) error {
	current, err := Load(ctx, database)
	if err != nil {
		return err
	}
	for _, field := range []struct {
		set  bool
		name string
	}{
		{input.Enabled != nil, "enabled"}, {input.P2PLimit != nil, "p2p_limit"}, {input.Route != nil, "route"},
		{input.MaxPeople != nil, "max_people"}, {input.TurnMode != nil, "turn_mode"},
		{input.TurnURLs != nil, "turn_urls"}, {input.TurnSecret != nil, "turn_secret"},
	} {
		if field.set && slices.Contains(current.Locked, field.name) {
			return &LockedError{Field: field.name}
		}
	}
	invalid := func(detail string) error { return &InvalidSettingsError{Detail: detail} }
	switch {
	case input.P2PLimit != nil && (*input.P2PLimit < 2 || *input.P2PLimit > 6):
		return invalid("the peer-to-peer limit must be 2 to 6")
	case input.MaxPeople != nil && (*input.MaxPeople < 2 || *input.MaxPeople > 100):
		return invalid("the most people in a call must be 2 to 100")
	case input.CameraMaxKbps != nil && (*input.CameraMaxKbps < 300 || *input.CameraMaxKbps > 8000):
		return invalid("the camera bitrate must be 300 to 8000 kb/s")
	case input.ScreenMaxHeight != nil && !slices.Contains(ScreenHeights, *input.ScreenMaxHeight):
		return invalid("the screen height must be 720, 1080, 1440 or 2160")
	case input.ScreenMaxFps != nil && (*input.ScreenMaxFps < 5 || *input.ScreenMaxFps > 60):
		return invalid("the screen frame rate must be 5 to 60")
	}
	var urls []string
	if input.TurnURLs != nil {
		urls = []string{}
		for _, url := range input.TurnURLs {
			if url = strings.TrimSpace(url); url != "" {
				if !config.ValidIceURL(url) {
					return invalid("each TURN URL must start with turn:, turns: or stun:")
				}
				urls = append(urls, url)
			}
		}
	}
	var secret []byte
	if input.TurnSecret != nil {
		if plain := strings.TrimSpace(*input.TurnSecret); plain != "" {
			if secret, err = secretbox.EncryptSecret(appKey, plain); err != nil {
				return invalid("the TURN secret could not be encrypted")
			}
		}
	}
	mode := current.TurnMode
	if input.TurnMode != nil {
		mode = *input.TurnMode
	}
	if mode == config.TurnExternal {
		hasURLs := current.TurnURLs
		if urls != nil {
			hasURLs = urls
		}
		if len(hasURLs) == 0 || (secret == nil && current.TurnSecret == nil) {
			return invalid("an external TURN server needs its URLs and its shared secret")
		}
	}

	tx, err := database.ImmediateTransaction(ctx)
	if err != nil {
		return err
	}
	defer tx.Rollback()
	var joined any
	if urls != nil {
		joined = strings.Join(urls, ",")
	}
	if _, err := tx.ExecContext(ctx, "UPDATE instance_settings SET calls_enabled = COALESCE($1, calls_enabled), "+
		"calls_p2p_limit = COALESCE($2, calls_p2p_limit), calls_route = COALESCE($10, calls_route), "+
		"calls_max_people = COALESCE($11, calls_max_people), calls_turn_mode = COALESCE($3, calls_turn_mode), "+
		"calls_turn_urls = COALESCE($4, calls_turn_urls), calls_turn_secret = COALESCE($5, calls_turn_secret), "+
		"calls_camera_max_kbps = COALESCE($6, calls_camera_max_kbps), "+
		"calls_screen_max_height = COALESCE($7, calls_screen_max_height), "+
		"calls_screen_max_fps = COALESCE($8, calls_screen_max_fps), updated_at = $9 WHERE id = 1",
		flagOrNil(input.Enabled), numberOrNil(input.P2PLimit), textOrNil(input.TurnMode), joined, bytesOrNil(secret),
		numberOrNil(input.CameraMaxKbps), numberOrNil(input.ScreenMaxHeight), numberOrNil(input.ScreenMaxFps), now,
		textOrNil(input.Route), numberOrNil(input.MaxPeople)); err != nil {
		return err
	}
	var metadataURLs any
	if urls != nil {
		metadataURLs = urls
	}
	if err := audit.RecordGlobal(ctx, tx, audit.Entry{ActorID: &actorID, Action: "instance.calls_updated",
		Outcome: audit.Success, ResourceType: "installation", RequestID: requestID, Now: now,
		Metadata: map[string]any{
			"enabled":             input.Enabled,
			"p2p_limit":           input.P2PLimit,
			"route":               input.Route,
			"max_people":          input.MaxPeople,
			"turn_mode":           input.TurnMode,
			"turn_urls":           metadataURLs,
			"turn_secret_changed": input.TurnSecret != nil,
			"camera_max_kbps":     input.CameraMaxKbps,
			"screen_max_height":   input.ScreenMaxHeight,
			"screen_max_fps":      input.ScreenMaxFps,
		}}); err != nil {
		return err
	}
	return tx.Commit()
}

// IsSettingsError is an error of Save that a handler maps to a problem (422 or 409).
func IsSettingsError(err error) bool {
	var invalid *InvalidSettingsError
	var locked *LockedError
	return errors.As(err, &invalid) || errors.As(err, &locked)
}

func flagOrNil(v *bool) any {
	if v == nil {
		return nil
	}
	if *v {
		return int64(1)
	}
	return int64(0)
}

func numberOrNil[T uint8 | uint32](v *T) any {
	if v == nil {
		return nil
	}
	return int64(*v)
}

func textOrNil[T ~string](v *T) any {
	if v == nil {
		return nil
	}
	return string(*v)
}

func bytesOrNil(v []byte) any {
	if v == nil {
		return nil
	}
	return v
}

func splitURLs(urls string) []string {
	out := []string{}
	for _, url := range strings.Split(urls, ",") {
		if url = strings.TrimSpace(url); url != "" {
			out = append(out, url)
		}
	}
	return out
}
