package mailsend

// The mail.send job (spec §5.3). Its first run for a held message releases it (mailstore Release:
// build, sign, seal, file into Sent and the thread, queue the recipients) and tells the mailbox's readers with
// thread.updated. Every run then delivers what is due of a released message (DeliverDue) and queues the next run
// for when a recipient is due again.
//
// A lasting release failure keeps the message held with its reason (dkim_inactive, or release_error for an error
// without a code) and fails the job; a database or blob store error holds it with release_failed and is retried.

import (
	"context"
	"encoding/json"
	"errors"
	"log/slog"
	"time"

	"github.com/coollabsio/orbit/server/internal/live"
	"github.com/coollabsio/orbit/server/internal/mailintake"
	"github.com/coollabsio/orbit/server/internal/mailstore"
	"github.com/coollabsio/orbit/server/internal/platform/files"
	"github.com/coollabsio/orbit/server/internal/platform/id"
	"github.com/coollabsio/orbit/server/internal/platform/jobs"
	"github.com/coollabsio/orbit/server/internal/platform/timestamp"
)

// SendJobState is what the mail.send job works with.
type SendJobState struct {
	Mail *mailstore.Store
	// Public addresses only: direct sending and workspace routes. Its Hostname is the HELO recorded on a sent
	// message's receipt.
	Delivery *DeliveryContext
	// allowPrivate: instance routes other than direct (a relay on the instance's own network, Mailpit in
	// development).
	InstanceDelivery *DeliveryContext
	// Local delivery (D11).
	Intake *mailintake.MailIntake
	// The deadline of all the calls of one run, from its claim (mailstore.SendTimeoutMs; shorter in tests). Must
	// stay below mailstore.SendingLeaseMs.
	SendTimeout time.Duration
}

// SendJobOutbound is the outbound id of a mail.send payload ({"outbound_id": "<id>"}).
func SendJobOutbound(payload json.RawMessage) (id.ID, error) {
	var body map[string]any
	if json.Unmarshal(payload, &body) == nil {
		if text, ok := body["outbound_id"].(string); ok {
			if parsed, err := id.Parse(text); err == nil {
				return parsed, nil
			}
		}
	}
	return id.ID{}, jobs.Permanent("mail.send needs an outbound_id")
}

// RunSendJob is one run of mail.send for outboundID at now (the database's time).
func RunSendJob(ctx context.Context, state *SendJobState, outboundID id.ID, now timestamp.Millis) error {
	var hostname *string
	if name := state.Delivery.Hostname.Get(); name != "" {
		hostname = &name
	}
	released, err := state.Mail.Release(ctx, outboundID, hostname, now)
	if err == nil {
		if released != nil {
			announce(ctx, state.Mail, released)
		}
		next, err := DeliverDue(ctx, state, outboundID, now)
		if err != nil {
			return err
		}
		if next != nil {
			// Never sooner than a second from now, so a run cannot spin.
			at := max(next.Int64(), now.Int64()+1000)
			if err := state.Mail.QueueSendRun(ctx, outboundID, timestamp.FromMillis(at)); err != nil {
				return jobs.Retryable(mailintake.MailErrorText(err))
			}
		}
		return nil
	}
	reason, retry := ReleaseFailure(err)
	if record := state.Mail.HoldRelease(ctx, outboundID, reason, now); record != nil {
		slog.Warn("recording a mail release failure", "error", mailintake.MailErrorText(record),
			"outbound_id", outboundID.String())
	}
	text := reason + ": " + mailintake.MailErrorText(err)
	slog.Warn("mail release failed", "error", text, "outbound_id", outboundID.String())
	if retry {
		return jobs.Retryable(text)
	}
	return jobs.Permanent(text)
}

// ReleaseFailure is the hold reason of a failed release and whether the job retries it. Only release_failed (a
// passing database or blob store error) is retried and swept again; any other error is permanent: release_error
// when it has no code of its own, which the sweep leaves alone.
func ReleaseFailure(err error) (string, bool) {
	var mailErr *mailstore.Error
	var quota *files.StorageQuotaExceededError
	switch {
	case errors.As(err, &quota):
		// From<UploadError> for MailError makes it QuotaExceeded.
		return "storage_quota", false
	case !errors.As(err, &mailErr):
		// Unavailable (the database) or Upload (the blob store).
		return "release_failed", true
	case mailErr.Kind == mailstore.KindUnprocessable:
		return mailErr.Code, false
	case mailErr.Kind == mailstore.KindQuotaExceeded:
		return "storage_quota", false
	case mailErr.Kind == mailstore.KindCrypto:
		return "decrypt_failed", false
	}
	return "release_error", false
}

// announce is thread.updated to the mailbox's readers; the message is stored either way.
func announce(ctx context.Context, store *mailstore.Store, released *mailstore.Released) {
	if len(released.Users) == 0 {
		return
	}
	events := []live.NewEvent{{
		Recipients: live.Users(released.Users...),
		Topic:      mailstore.MailTopic,
		Event: map[string]any{
			"type":       "thread.updated",
			"mailbox_id": released.MailboxID.String(),
			"thread_id":  released.ThreadID.String(),
		},
	}}
	if _, err := live.Of(store.Database()).Publish(ctx, released.WorkspaceID, events); err != nil {
		slog.Warn("mail events for the live socket", "error", err)
	}
}
