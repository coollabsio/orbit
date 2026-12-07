package app

import (
	"context"
	"log/slog"
	"net/netip"

	"github.com/coollabsio/orbit/server/internal/calls"
	"github.com/coollabsio/orbit/server/internal/calls/sfu"
	"github.com/coollabsio/orbit/server/internal/calls/turn"
	"github.com/coollabsio/orbit/server/internal/chat"
	"github.com/coollabsio/orbit/server/internal/platform/config"
	"github.com/coollabsio/orbit/server/internal/platform/db"
)

// Calls: Admin → Calls, the call sweeper, the built-in TURN server and the SFU. The call routes are in the chat
// mount.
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
		m.Service("call SFU", func(ctx context.Context) error { return runSfu(ctx, m.DB) })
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

// runSfu runs the SFU (calls in Relay mode, and calls past the peer-to-peer limit) and the service beside it while
// the server runs, when calls and the SFU are on. It binds the public address when this host has it, else every
// address. It reads the call settings once: a change in Admin → Calls needs a restart. Without an address or its
// port, calls stay peer to peer.
func runSfu(ctx context.Context, database *db.Database) error {
	settings, err := calls.Load(ctx, database)
	if err != nil {
		slog.Warn("call settings", "error", err.Error())
	}
	if err == nil && settings.Enabled && settings.SfuEnabled {
		ip := settings.PublicIP
		if !ip.IsValid() {
			ip, _ = turn.DetectPublicIP()
		}
		if !ip.IsValid() {
			slog.Warn("SFU not started: no address, set ORBIT_CALLS_PUBLIC_IP")
		} else {
			s, out, err := sfu.Start(ctx, sfu.Options{Bind: turn.ListenAddress(ip, settings.SfuPort),
				Public: netip.AddrPortFrom(ip, settings.SfuPort), CapKbps: uint64(settings.CameraMaxKbps)})
			if err != nil {
				slog.Warn("SFU not started", "error", err.Error(), "port", settings.SfuPort)
			} else {
				sfu.Install(database, s)
				defer sfu.Install(database, nil)
				return chat.RunSfuService(ctx, database, s, out)
			}
		}
	}
	<-ctx.Done()
	return nil
}
