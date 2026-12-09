package app

import (
	"context"
	"fmt"

	"github.com/coollabsio/orbit/server/internal/live"
	"github.com/coollabsio/orbit/server/internal/live/cluster"
)

// The live hub and the cluster member (D6). The member subscribes before the server accepts connections, so it
// misses nothing that the first clients do.
func init() {
	register(func(m *Mount) error {
		hub := live.Of(m.DB)
		member, err := cluster.Join(context.Background(), m.DB)
		if err != nil {
			return fmt.Errorf("cluster: %w", err)
		}
		m.Service("cluster member", member.Run)
		// After the drain the live sockets close with 1012, so the clients reconnect at once.
		m.OnShutdown("live sockets", func(context.Context) error {
			hub.Shutdown()
			return nil
		})
		return nil
	})
}
