package app

import (
	"context"
	"encoding/json"
	"log/slog"

	"github.com/coollabsio/orbit/server/internal/hooks"
	"github.com/coollabsio/orbit/server/internal/live/cluster"
)

// The storage settings across the cluster. A server that
// saved new settings, or whose mover forgot an emptied bucket, tells the others; each server also reloads them
// on every tick and after the listener lost messages.
func init() {
	register(func(m *Mount) error {
		c := cluster.Of(m.DB)
		hooks.StorageChanged = func() { c.Send(cluster.KindStorageChanged, nil) }
		reload := func(ctx context.Context) {
			if err := m.ObjectStorage.ReloadSaved(ctx); err != nil {
				slog.Warn("storage settings saved by another server", "error", err.Error())
			}
		}
		warnedLocalAttachments := false
		c.Subscribe(cluster.Subscriber{
			Kind:    cluster.KindStorageChanged,
			Receive: func(ctx context.Context, _ string, _ json.RawMessage) { reload(ctx) },
			Lost:    reload,
			Tick: func(ctx context.Context) {
				reload(ctx)
				if warnedLocalAttachments || c.Others() == 0 {
					return
				}
				if inS3, applied := m.ObjectStorage.AttachmentsInS3(); applied && !inS3 {
					// Each server has its own disk: files uploaded to one are missing on the others, and a
					// backup holds one server's files only.
					slog.Warn("other servers use this database, but attachments are on this server's disk: " +
						"turn on attachments in S3 (Admin → Storage)")
					warnedLocalAttachments = true
				}
			},
		})
		return nil
	})
}
