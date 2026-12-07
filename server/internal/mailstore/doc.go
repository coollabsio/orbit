// Package mailstore is the mail repository: domains, mailboxes, received messages (receipts), threads, labels,
// drafts, search on both backends, send routes and providers, send limits, suppressions, outbound sends and their
// release, vacation replies and the listener certificate.
// The routes are in package mailroutes; the transport (sending, SMTP listener, intake, delivery, DNS, ACME) is
// in other packages and calls this package.
//
// A received message is stored as an ordinary blob, sealed with the workspace data key (MailKeys, associated
// data ReceiptAAD(receipt_id) = "mail-raw:<receipt_id>"); mail_receipts.blob_id references it. DKIM private keys
// are sealed with the app key (dkimAAD), provider and route secrets with their own AAD (providerAAD, routeAAD).
// No HTML is stored: it is sanitized from the raw message on each view (package mail).
//
// # Naming
//
// The operations are methods of *Store (NewStore(database, uploads, appKey)), with ctx first. A transaction
// argument is a *sql.Tx. An optional argument or field is a pointer (nil: none). A plain enum is a string type
// with constants NamePrefix+Variant (MailFolderInbox); NotReadyReason is the exception: NotReadyDomainUnverified, …
// An enum with data is a struct (Kind field + payload) or one type per variant; see the comment of the file.
// The send flow has outcome types: AttemptResult{Kind: AttemptDelivered|AttemptBounced|AttemptDeferred, …},
// Claim{Kind: ClaimNotReleased|ClaimPaused|ClaimLimited|ClaimClaimed, …}, DeferCause and BounceKind.
// The test hooks SendDraftBetween and ReleaseBetween take a between func() (nil: none).
//
// Errors are *Error values with a Kind: ErrNotFound, Forbidden(code), Conflict(code), Invalid(field),
// Unprocessable(code), MessageTooLarge(limit, size), NotReady(reason), DraftSending(outboundID),
// ErrQuotaExceeded, ErrRateLimited, ErrCrypto. errors.Is(err, ErrNotFound) and
// errors.Is(err, Conflict("label_exists")) work. A database or upload error is returned as it is.
//
// Live events: live.Of(database).Publish(ctx, workspaceID, []live.NewEvent{…}) after the commit.
package mailstore
