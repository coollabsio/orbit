package main

import (
	"context"
	"errors"
	"fmt"
	"log/slog"
	"net"
	"net/http"
	"os"
	"os/signal"
	"syscall"
	"time"

	"github.com/coollabsio/orbit/server/internal/pushrelay"
)

// runPushRelay runs `orbit push-relay` and `orbit push-relay healthcheck`. The relay reads only its own variables
// and opens no database, so the global path options do not apply.
func runPushRelay(path string, c *cli) int {
	if len(c.flags) > 0 || c.database != nil || c.attachments != nil || c.backups != nil || c.maxFileBytes != nil ||
		c.maxRequestBytes != nil || c.listen != nil || c.origin != nil || c.output != nil || c.email != nil {
		fmt.Fprintln(os.Stderr, "error: unexpected argument found")
		return 2
	}
	cfg, err := pushrelay.LoadConfig(os.Getenv)
	if path == "push-relay healthcheck" {
		return pushRelayHealthcheck(cfg.Addr)
	}
	if err != nil {
		fmt.Fprintf(os.Stderr, "orbit push-relay: invalid configuration:\n%v\n", err)
		return 2
	}
	sealer, err := pushrelay.NewSealer(cfg.SealKey)
	if err != nil {
		fmt.Fprintln(os.Stderr, "orbit push-relay: ORBIT_PUSH_RELAY_SEAL_KEY is not usable")
		return 2
	}
	apns := pushrelay.NewAPNsClient(cfg.APNsKey, cfg.KeyID, cfg.TeamID, cfg.Topic)
	server := &http.Server{
		Addr:              cfg.Addr,
		Handler:           pushrelay.NewServer(sealer, apns, cfg.TrustProxy, cfg.ClientIPHeader).Handler(),
		ReadHeaderTimeout: 5 * time.Second,
		ReadTimeout:       10 * time.Second,
		WriteTimeout:      30 * time.Second,
		IdleTimeout:       120 * time.Second,
		MaxHeaderBytes:    16 << 10,
	}

	ctx, stop := signal.NotifyContext(context.Background(), os.Interrupt, syscall.SIGTERM)
	defer stop()
	listener, err := net.Listen("tcp", cfg.Addr)
	if err != nil {
		fmt.Fprintf(os.Stderr, "orbit push-relay: listen on %s: %v\n", cfg.Addr, err)
		return 1
	}
	served := make(chan error, 1)
	go func() { served <- server.Serve(listener) }()
	slog.Info("push relay listening", "address", cfg.Addr, "topic", cfg.Topic)

	select {
	case err := <-served:
		fmt.Fprintf(os.Stderr, "orbit push-relay: %v\n", err)
		return 1
	case <-ctx.Done():
	}
	slog.Info("push relay shutting down")
	shutdownCtx, cancel := context.WithTimeout(context.Background(), 20*time.Second)
	defer cancel()
	if err := server.Shutdown(shutdownCtx); err != nil && !errors.Is(err, http.ErrServerClosed) {
		fmt.Fprintf(os.Stderr, "orbit push-relay: shutdown: %v\n", err)
		return 1
	}
	return 0
}

// pushRelayHealthcheck is 0 when the relay on this machine answers GET /healthz with 200, else 1.
func pushRelayHealthcheck(addr string) int {
	_, port, err := net.SplitHostPort(addr)
	if err != nil {
		return 1
	}
	client := &http.Client{Timeout: 3 * time.Second}
	response, err := client.Get("http://" + net.JoinHostPort("127.0.0.1", port) + "/healthz")
	if err != nil {
		return 1
	}
	response.Body.Close()
	if response.StatusCode != http.StatusOK {
		return 1
	}
	return 0
}
