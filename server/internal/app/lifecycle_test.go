package app

import (
	"context"
	"errors"
	"net"
	"path/filepath"
	"strings"
	"testing"
	"testing/fstest"
	"time"

	"github.com/coollabsio/orbit/server/internal/platform/config"
)

// A service that ends before shutdown stops the server (Serve), and the shutdown steps run only after the
// services drained.
func TestServeLifecycle(t *testing.T) {
	for _, test := range []struct {
		name      string
		endsEarly bool
		want      string
	}{
		{"shutdown", false, ""},
		{"service ends early", true, "background service failed: background service stopped after shutdown"},
	} {
		t.Run(test.name, func(t *testing.T) {
			var order []string
			saved := mounts
			t.Cleanup(func() { mounts = saved })
			register(func(m *Mount) error {
				m.Service("test", func(ctx context.Context) error {
					if !test.endsEarly {
						<-ctx.Done()
					}
					order = append(order, "service")
					return nil
				})
				m.OnShutdown("test", func(context.Context) error {
					order = append(order, "shutdown step")
					return nil
				})
				return nil
			})
			server, err := Build(context.Background(), testConfig(t), Options{Version: "0.0.0-test", Frontend: fstest.MapFS{}})
			if err != nil {
				t.Fatal(err)
			}
			defer server.Close()
			listener, err := net.Listen("tcp", "127.0.0.1:0")
			if err != nil {
				t.Fatal(err)
			}
			ctx, stop := context.WithCancel(context.Background())
			if !test.endsEarly {
				time.AfterFunc(200*time.Millisecond, stop)
			}
			defer stop()
			got := ""
			if err := server.Serve(ctx, listener); err != nil {
				got = err.Error()
			}
			if got != test.want {
				t.Fatalf("Serve: %q, want %q", got, test.want)
			}
			if strings.Join(order, ", ") != "service, shutdown step" {
				t.Fatalf("order: %v", order)
			}
		})
	}
}

func testConfig(t *testing.T) config.Config {
	dir := t.TempDir()
	cfg := config.Default()
	cfg.Environment = config.EnvironmentDevelopment
	cfg.Data.Database = filepath.Join(dir, "orbit.sqlite")
	cfg.Data.Attachments = filepath.Join(dir, "attachments")
	cfg.Data.Backups = filepath.Join(dir, "backups")
	key := config.AppKey{1}
	cfg.AppKey = &key
	cfg.HTTP.ShutdownDelaySeconds = 0
	if err := cfg.Validate(); err != nil {
		t.Fatal(errors.Join(errors.New("test config"), err))
	}
	return cfg
}
