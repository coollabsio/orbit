package app

import (
	"context"
	"log/slog"

	"github.com/coollabsio/orbit/server/internal/calls"
	"github.com/coollabsio/orbit/server/internal/calls/turn"
	"github.com/coollabsio/orbit/server/internal/chat"
	"github.com/coollabsio/orbit/server/internal/platform/config"
	"github.com/coollabsio/orbit/server/internal/platform/db"
)

// Calls: Admin → Calls, the call sweeper and the built-in TURN server. The call routes are in the chat mount; the
// SFU starts here too.
func init() {
	register(func(m *Mount) error {
		var appKey *[32]byte
		if m.Config.AppKey != nil {
			key := [32]byte(*m.Config.AppKey)
			appKey = &key
		}
		calls.Register(m.Router, m.Auth, m.DB, appKey)
		m.Service("call sweeper", func(ctx context.Context) error { return chat.RunCallSweeper(ctx, m.DB) })
		if appKey != nil {
			m.Service("turn", func(ctx context.Context) error { return runTurn(ctx, m.DB, appKey) })
		}
		return nil
	})
}

// runTurn serves the built-in TURN server while the server runs. It reads the call settings once: a change in
// Admin → Calls needs a restart. A port in use or no address is logged, and calls still work where devices reach
// each other.
func runTurn(ctx context.Context, database *db.Database, appKey *[32]byte) error {
	settings, err := calls.Load(ctx, database)
	if err != nil {
		slog.Warn("call settings", "error", err.Error())
	}
	if err == nil && settings.Enabled && settings.TurnMode == config.TurnBuiltin {
		ip := settings.PublicIP
		if !ip.IsValid() {
			ip, _ = turn.DetectPublicIP()
		}
		var sfuPort uint16
		if settings.SfuEnabled {
			sfuPort = settings.SfuPort
		}
		listener, err := turn.Listen(turn.Options{PublicIP: ip, Port: settings.TurnPort,
			RelayPorts: settings.RelayPorts, AllowPrivate: settings.AllowPrivate, SfuPort: sfuPort,
			Secret: calls.BuiltinSecret(appKey)})
		if err != nil {
			slog.Warn("built-in TURN server not started", "error", err.Error(), "port", settings.TurnPort)
		} else {
			defer listener.Close()
		}
	}
	<-ctx.Done()
	return nil
}
