package mailsend

// Delivery of a released message (spec §5.3 steps 5–7, §5.4). Each run of mail.send claims the due
// recipients, sends to them and records each result, then says when to run again.
//
//   - No double send. The recipients are `sending` with the attempt's ID and committed before anything is sent
//     (ClaimRecipients); only then do they go out, and the results are recorded for that attempt only. All the
//     calls of a run share one deadline, SendJobState.SendTimeout after the claim.
//   - Local recipients (D11): an address of a domain of this instance goes straight to intake (SourceLocal) with
//     the same signed bytes.
//   - Routes: the From domain's route. direct and smtp send one envelope per recipient with the VERP sender
//     bounce+{token}@{from domain}; resend one per recipient with the From address and the correlation
//     {outbound id}:{recipient id}; the other kinds one call for all recipients with the outbound's ID.

import (
	"context"
	"errors"
	"fmt"
	"log/slog"
	"net/netip"
	"sync"
	"time"

	"github.com/coollabsio/orbit/server/internal/mail"
	"github.com/coollabsio/orbit/server/internal/mailintake"
	"github.com/coollabsio/orbit/server/internal/mailstore"
	"github.com/coollabsio/orbit/server/internal/platform/id"
	"github.com/coollabsio/orbit/server/internal/platform/jobs"
	"github.com/coollabsio/orbit/server/internal/platform/timestamp"
)

// timedOut is the response of the recipients of a call that took longer than the send timeout.
const timedOut = "Timed out"

// parallelSends is how many single-recipient sends of one run go at the same time.
const parallelSends = 8

// Attempt is From<RecipientOutcome> for AttemptResult: the outcome's flags pick the kind.
func Attempt(outcome RecipientOutcome) mailstore.AttemptResult {
	switch outcome.Kind {
	case Accepted:
		return mailstore.AttemptResult{Kind: mailstore.AttemptDelivered, ProviderMessageID: outcome.ProviderMessageID}
	case Bounced:
		kind := mailstore.BounceKindHard
		if outcome.Rejected {
			kind = mailstore.BounceKindRejected
		}
		return mailstore.AttemptResult{Kind: mailstore.AttemptBounced, Response: outcome.Response, BounceKind: kind}
	default:
		cause := mailstore.DeferCauseTemporary
		if outcome.RouteError {
			cause = mailstore.DeferCauseRoute
		}
		return mailstore.AttemptResult{Kind: mailstore.AttemptDeferred, Response: outcome.Response, Cause: cause}
	}
}

// NextRun is when the message's next mail.send run is due; nil: no run (every recipient is final, or the
// message waits for something else, a pause).
type NextRun = *timestamp.Millis

func retry(err error) error { return jobs.Retryable(mailintake.MailErrorText(err)) }

// DeliverDue is one delivery run for released message outboundID at now.
func DeliverDue(ctx context.Context, state *SendJobState, outboundID id.ID, now timestamp.Millis) (NextRun, error) {
	repo := state.Mail
	if _, err := repo.RequeueStaleSending(ctx, mailstore.SendingLeaseMs, now); err != nil {
		return nil, retry(err)
	}
	outbound, err := repo.OutboundDelivery(ctx, outboundID, now)
	if err != nil {
		return nil, retry(err)
	}
	if outbound == nil {
		return nil, nil
	}
	attemptID := id.New()
	claim, err := repo.ClaimRecipients(ctx, outboundID, attemptID, now)
	if err != nil {
		return nil, retry(err)
	}
	var recipients []mailstore.RecipientRow
	switch claim.Kind {
	case mailstore.ClaimNotReleased:
		return nil, nil
	case mailstore.ClaimPaused:
		// The Outbox shows why it waits.
		repo.AnnounceOutbounds(ctx, []id.ID{outboundID})
		return nil, nil
	case mailstore.ClaimLimited:
		repo.AnnounceOutbounds(ctx, []id.ID{outboundID})
		until := claim.Until
		return &until, nil
	default:
		if claim.Changed {
			repo.AnnounceOutbounds(ctx, []id.ID{outboundID})
		}
		recipients = claim.Recipients
	}
	if len(recipients) == 0 {
		next, err := repo.NextDelivery(ctx, outboundID, now)
		if err != nil {
			return nil, retry(err)
		}
		return next, nil
	}
	// One deadline for every call of this run, so the run ends well inside the lease of the recipients it claimed.
	deadline := time.Now().Add(state.SendTimeout)

	var outcomes []mailstore.RecipientAttempt
	raw, err := repo.ReadSentRaw(ctx, outbound.ReceiptID)
	var mailErr *mailstore.Error
	switch {
	case err == nil:
		sent, err := sendRaw(ctx, state, outbound, recipients, raw, now, deadline)
		if err != nil {
			return nil, err
		}
		for _, s := range sent {
			outcomes = append(outcomes, mailstore.RecipientAttempt{RecipientID: s.id, Result: Attempt(s.outcome)})
		}
	case !errors.As(err, &mailErr) && !mailintake.IsUploadError(err):
		// The claimed recipients stay `sending` until the lease ends, then go again.
		return nil, jobs.Retryable(err.Error())
	default:
		// Gone or not decryptable stays so; another store error may pass.
		lasting := errors.Is(err, mailstore.ErrNotFound) || errors.Is(err, mailstore.ErrCrypto)
		response := mailstore.Unreadable + ": " + mailintake.MailErrorText(err)
		for _, r := range recipients {
			result := mailstore.AttemptResult{Kind: mailstore.AttemptDeferred, Response: response,
				Cause: mailstore.DeferCauseUnreadable}
			if lasting {
				result = mailstore.AttemptResult{Kind: mailstore.AttemptBounced, Response: response,
					BounceKind: mailstore.BounceKindUnreadable}
			}
			outcomes = append(outcomes, mailstore.RecipientAttempt{RecipientID: r.ID, Result: result})
		}
	}
	recorded, err := repo.RecordOutcomes(ctx, outboundID, attemptID, outcomes, now)
	if err != nil {
		return nil, retry(err)
	}
	repo.AnnounceOutbounds(ctx, []id.ID{outboundID})
	if recorded.NextAt != nil && !recorded.Done {
		return recorded.NextAt, nil
	}
	return nil, nil
}

type idOutcome struct {
	id      id.ID
	outcome RecipientOutcome
}

// sendRaw sends raw to the claimed recipients: the local ones through intake, the others by the route.
func sendRaw(ctx context.Context, state *SendJobState, outbound *mailstore.OutboundDelivery,
	recipients []mailstore.RecipientRow, raw []byte, now timestamp.Millis, deadline time.Time) ([]idOutcome, error) {
	localDomains := map[string]bool{}
	var local, remote []mailstore.RecipientRow
	for _, r := range recipients {
		domain := domainOf(r.Address)
		isLocal, known := localDomains[domain]
		if !known {
			found, err := state.Mail.IsLocalDomain(ctx, domain)
			if err != nil {
				return nil, retry(err)
			}
			localDomains[domain], isLocal = found, found
		}
		if isLocal {
			local = append(local, r)
		} else {
			remote = append(remote, r)
		}
	}
	outcomes, byRoute, err := deliverLocal(ctx, state, outbound, local, raw, now, deadline)
	if err != nil {
		return nil, err
	}
	remote = append(remote, byRoute...)
	if len(remote) > 0 {
		routed, err := deliverByRoute(ctx, state, outbound, remote, raw, now, deadline)
		if err != nil {
			return nil, err
		}
		outcomes = append(outcomes, routed...)
	}
	return outcomes, nil
}

// deliverLocal: local recipients go to intake in one message (all or nothing, as from the listener). It returns
// their outcomes and the recipients that turned out not to be local after all.
func deliverLocal(ctx context.Context, state *SendJobState, outbound *mailstore.OutboundDelivery,
	recipients []mailstore.RecipientRow, raw []byte, now timestamp.Millis, deadline time.Time) ([]idOutcome,
	[]mailstore.RecipientRow, error) {
	var outcomes []idOutcome
	var notLocal []mailstore.RecipientRow
	var accepted []id.ID
	var intakeRecipients []mailintake.Recipient
	for _, r := range recipients {
		found, err := state.Mail.LookupRecipient(ctx, r.Address, now)
		if err != nil {
			return nil, nil, retry(err)
		}
		// The listener's answers at RCPT TO, as a remote sender would get them.
		var refused RecipientOutcome
		switch found.Kind {
		case mailstore.RecipientAccept:
			intakeRecipients = append(intakeRecipients, mailintake.Recipient{Kind: mailintake.RecipientMailbox,
				WorkspaceID: found.WorkspaceID, AddressID: found.AddressID, Rcpt: r.Address})
			accepted = append(accepted, r.ID)
			continue
		case mailstore.RecipientHealthTest:
			intakeRecipients = append(intakeRecipients, mailintake.Recipient{Kind: mailintake.RecipientHealthTest,
				TestID: found.TestID, Rcpt: r.Address})
			accepted = append(accepted, r.ID)
			continue
		case mailstore.RecipientBounce:
			// A bounce address of this instance: intake reads it as a DSN and drops it.
			intakeRecipients = append(intakeRecipients, mailintake.Recipient{Kind: mailintake.RecipientBounce,
				RecipientID: found.RecipientID, Rcpt: r.Address})
			accepted = append(accepted, r.ID)
			continue
		case mailstore.RecipientNotLocal:
			notLocal = append(notLocal, r)
			continue
		case mailstore.RecipientUnknownUser, mailstore.RecipientBadBounce:
			refused = Bounce("550 5.1.1 No such user here")
		case mailstore.RecipientInvalid:
			refused = Bounce("501 5.1.3 The address is not valid")
		case mailstore.RecipientDomainUnavailable:
			// The receiving side's state, not the address.
			refused = Reject(mailstore.LocalDomainUnavailable)
		case mailstore.RecipientMailboxSuspended:
			refused = Reject(mailstore.LocalMailboxSuspended)
		}
		outcomes = append(outcomes, idOutcome{r.ID, refused})
	}
	if len(intakeRecipients) == 0 {
		return outcomes, notLocal, nil
	}
	helo := state.Delivery.Hostname.Get()
	if helo == "" {
		helo = "orbit"
	}
	from := outbound.FromAddress
	fromDomain := outbound.FromDomain
	message := mailintake.InboundMessage{
		Source:     mailintake.Source{Kind: mailintake.SourceLocal},
		Raw:        append([]byte(nil), raw...),
		MailFrom:   &from,
		Recipients: intakeRecipients,
		PeerIP:     netip.AddrFrom4([4]byte{127, 0, 0, 1}),
		Helo:       helo,
		// Not stored for a local message (its receipt says {"local":true}); a health test records it.
		Auth: mail.AuthOutcome{Spf: mail.VerdictNone, Dkim: mail.VerdictPass, Dmarc: mail.DmarcVerdictNone,
			DkimDomain: &fromDomain, FromDomain: &fromDomain},
	}
	callCtx, cancel := context.WithDeadline(ctx, deadline)
	defer cancel()
	_, err := state.Intake.Accept(callCtx, message)
	var outcome RecipientOutcome
	var temporary *mailintake.TemporaryError
	switch {
	case callCtx.Err() != nil && time.Now().After(deadline):
		outcome = Defer(timedOut)
	case err == nil:
		outcome = Accept(nil)
	case errors.Is(err, mailintake.ErrTooLarge):
		outcome = Reject(mailstore.LocalTooLarge)
	case errors.Is(err, mailintake.ErrQuotaExceeded):
		outcome = Defer("452 4.2.2 The recipient's workspace is over its storage quota")
	case errors.As(err, &temporary):
		outcome = Defer("451 4.3.0 The message could not be stored: " + temporary.Text)
	default:
		outcome = Defer("451 4.3.0 The message could not be stored: " + err.Error())
	}
	for _, recipientID := range accepted {
		outcomes = append(outcomes, idOutcome{recipientID, outcome})
	}
	return outcomes, notLocal, nil
}

// deliverByRoute is the route's outcomes for recipients.
func deliverByRoute(ctx context.Context, state *SendJobState, outbound *mailstore.OutboundDelivery,
	recipients []mailstore.RecipientRow, raw []byte, now timestamp.Millis, deadline time.Time) ([]idOutcome, error) {
	allRoute := func(response string) []idOutcome {
		out := make([]idOutcome, len(recipients))
		for i, r := range recipients {
			out[i] = idOutcome{r.ID, RouteError(response)}
		}
		return out
	}
	if outbound.DomainID == nil {
		return allRoute("Route error: the sending domain was removed."), nil
	}
	route, secrets, err := state.Mail.RouteForDomain(ctx, *outbound.DomainID)
	var mailErr *mailstore.Error
	switch {
	case err != nil && !errors.As(err, &mailErr):
		return nil, jobs.Retryable(err.Error())
	case err != nil:
		return allRoute(fmt.Sprintf("Route error: the route cannot be read (%s).", err)), nil
	case route == nil:
		return allRoute("Route error: the domain has no send route."), nil
	}
	// The route that sends these recipients, before the send: a provider's event can come back before the
	// outcomes are recorded. A failure here only costs the event matching.
	ids := make([]id.ID, len(recipients))
	for i, r := range recipients {
		ids[i] = r.ID
	}
	if err := state.Mail.RecordAttemptRoute(ctx, outbound.OutboundID, ids, route.ID); err != nil {
		slog.Warn("recording the route of a mail attempt", "error", err.Error(), "route_id", route.ID.String())
	}
	// A relay of the instance may be on its own network; direct sending never is.
	deliveryCtx := state.Delivery
	if route.WorkspaceID == nil && route.Kind != mailstore.SendRouteKindDirect {
		deliveryCtx = state.InstanceDelivery
	}
	// Orbit Cloud never sends from its own servers: port 25 there is for incoming mail only.
	var adapter Delivery
	if route.Kind == mailstore.SendRouteKindDirect && state.Mail.Cloud() {
		adapter = Refuse{"Orbit Cloud does not send mail directly. Use an SMTP relay or an email API route."}
	} else {
		adapter = AdapterFor(route, secrets, deliveryCtx)
	}
	bounceKey := state.Mail.BounceKey()
	oneByOne := route.Kind == mailstore.SendRouteKindDirect || route.Kind == mailstore.SendRouteKindSmtp ||
		route.Kind == mailstore.SendRouteKindResend
	callCtx, cancel := context.WithDeadline(ctx, deadline)
	defer cancel()
	var byAddress []Result
	if oneByOne {
		results := make([][]Result, len(recipients))
		slots := make(chan struct{}, parallelSends)
		var wg sync.WaitGroup
		for i, r := range recipients {
			var mailFrom, correlation string
			if route.Kind == mailstore.SendRouteKindResend {
				mailFrom, correlation = outbound.FromAddress, outbound.OutboundID.String()+":"+r.ID.String()
			} else {
				mailFrom = mail.BounceLocalPart(r.ID.Bytes(), bounceKey) + "@" + outbound.FromDomain
				correlation = r.ID.String()
			}
			bytes := WithProviderHeaders(ProviderHeaders(route.Kind, &route.Settings, correlation), raw)
			address := r.Address
			wg.Add(1)
			go func() {
				defer wg.Done()
				slots <- struct{}{}
				defer func() { <-slots }()
				// A call that would start after the deadline does not start.
				if !time.Now().Before(deadline) {
					results[i] = []Result{{address, Defer(timedOut)}}
					return
				}
				outgoing := &Outgoing{Raw: bytes, MailFrom: mailFrom, FromDomain: outbound.FromDomain,
					Recipients: []string{address}, Correlation: correlation}
				results[i] = deliverBefore(callCtx, adapter, outgoing, deadline)
			}()
		}
		wg.Wait()
		for _, r := range results {
			byAddress = append(byAddress, r...)
		}
	} else {
		correlation := outbound.OutboundID.String()
		bytes := WithProviderHeaders(ProviderHeaders(route.Kind, &route.Settings, correlation), raw)
		addresses := make([]string, len(recipients))
		for i, r := range recipients {
			addresses[i] = r.Address
		}
		outgoing := &Outgoing{Raw: bytes, MailFrom: outbound.FromAddress, FromDomain: outbound.FromDomain,
			Recipients: addresses, Correlation: correlation}
		byAddress = deliverBefore(callCtx, adapter, outgoing, deadline)
	}

	outcomes := make([]idOutcome, 0, len(recipients))
	for _, r := range recipients {
		outcome := RouteError("Route error: the route gave no result.")
		for i, result := range byAddress {
			if result.Address == r.Address {
				outcome = result.Outcome
				byAddress[i] = byAddress[len(byAddress)-1]
				byAddress = byAddress[:len(byAddress)-1]
				break
			}
		}
		outcomes = append(outcomes, idOutcome{r.ID, outcome})
	}
	// The route's last send: its time when anything went, else the first temporary failure.
	accepted := false
	var failure *string
	for _, o := range outcomes {
		if o.outcome.Kind == Accepted {
			accepted = true
		}
		if o.outcome.Kind == Deferred && failure == nil {
			response := o.outcome.Response
			failure = &response
		}
	}
	if accepted {
		failure = nil
	}
	if accepted || failure != nil {
		if err := state.Mail.RecordRouteResult(ctx, route.ID, now, failure); err != nil {
			slog.Warn("recording a send route result", "error", err.Error(), "route_id", route.ID.String())
		}
	}
	return outcomes, nil
}

// deliverBefore runs the adapter and, when deadline passes first, defers every recipient with "Timed out". The
// adapter's own calls end with ctx.
func deliverBefore(ctx context.Context, adapter Delivery, outgoing *Outgoing, deadline time.Time) []Result {
	done := make(chan []Result, 1)
	go func() { done <- adapter.Deliver(ctx, outgoing) }()
	select {
	case results := <-done:
		if time.Now().Before(deadline) {
			return results
		}
	case <-ctx.Done():
	}
	return all(outgoing.Recipients, Defer(timedOut))
}
