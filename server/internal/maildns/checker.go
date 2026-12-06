package maildns

import (
	"context"
	"encoding/json"
	"errors"

	"github.com/coollabsio/orbit/server/internal/mailstore"
	"github.com/coollabsio/orbit/server/internal/platform/config"
	"github.com/coollabsio/orbit/server/internal/platform/id"
	"github.com/coollabsio/orbit/server/internal/platform/jobs"
	"github.com/coollabsio/orbit/server/internal/platform/timestamp"
)

// DnsChecker runs the DNS checks: the mail.dns_check job and its scheduled sweep.
type DnsChecker struct {
	repository *mailstore.Store
	dns        DnsLookup
	hostname   *MailHostname
	mode       config.MailMode
	clock      *jobs.JobStore
}

func NewDnsChecker(repository *mailstore.Store, dns DnsLookup, hostname *MailHostname,
	mode config.MailMode) *DnsChecker {
	return &DnsChecker{repository: repository, dns: dns, hostname: hostname, mode: mode,
		clock: jobs.NewJobStore(repository.Database())}
}

// CheckDomain checks one domain at now and stores the result. nil when the domain is gone.
func (c *DnsChecker) CheckDomain(ctx context.Context, domainID id.ID, now timestamp.Millis) (*mailstore.DomainStatus, error) {
	domain, err := c.repository.DomainForCheck(ctx, domainID)
	if err != nil || domain == nil {
		return nil, err
	}
	report := Inspect(ctx, c.dns, domain, c.hostname.Get(), c.mode)
	dkimOK := report.Dkim == mailstore.RecordOk
	status, err := c.repository.RecordDnsReport(ctx, domainID, report, now)
	if err != nil {
		return nil, err
	}
	// The record checked is the newest pending or active key's: when it is a pending key and its record is
	// published, it takes over.
	if dkimOK && domain.Dkim != nil && domain.Dkim.Status == "pending" {
		if _, err := c.repository.ActivateDkim(ctx, domainID, domain.Dkim.Selector, now); err != nil {
			return nil, err
		}
	}
	if _, err := c.repository.RetireDkimKeys(ctx, domainID, now); err != nil {
		return nil, err
	}
	return status, nil
}

// CheckDue checks every domain that is due at now; returns how many were checked.
func (c *DnsChecker) CheckDue(ctx context.Context, now timestamp.Millis) (int, error) {
	due, err := c.repository.DomainsDue(ctx, now)
	if err != nil {
		return 0, err
	}
	for _, domainID := range due {
		if _, err := c.CheckDomain(ctx, domainID, now); err != nil {
			return 0, err
		}
	}
	return len(due), nil
}

// Run is the job handler. Payload {"domain_id": …} checks that domain (Check now); {} is the scheduled sweep.
func (c *DnsChecker) Run(ctx context.Context, payload json.RawMessage) error {
	now, err := c.clock.DatabaseNow(ctx)
	if err != nil {
		return jobs.Retryable("mail DNS check: database time")
	}
	invalid := jobs.Permanent("invalid mail.dns_check payload")
	// Only an object has fields; any other payload is the sweep.
	var object map[string]json.RawMessage
	var domainField json.RawMessage
	if json.Unmarshal(payload, &object) == nil && object != nil {
		domainField = object["domain_id"]
	}
	if domainField == nil || string(domainField) == "null" {
		_, err = c.CheckDue(ctx, now)
	} else {
		var text string
		if json.Unmarshal(domainField, &text) != nil {
			return invalid
		}
		domainID, parseErr := id.Parse(text)
		if parseErr != nil {
			return invalid
		}
		_, err = c.CheckDomain(ctx, domainID, now)
	}
	if err != nil {
		return jobs.Retryable("mail DNS check: " + mailErrorText(err))
	}
	return nil
}

// Handler is Run as a jobs.Handler, for the worker's mail.dns_check kind (mailstore.DnsCheckKind()).
func (c *DnsChecker) Handler() jobs.Handler {
	return func(ctx context.Context, job jobs.JobContext) error { return c.Run(ctx, job.Job.Payload) }
}

// mailErrorText is MailError's Display: a database error is MailError::Unavailable.
func mailErrorText(err error) string {
	var mailError *mailstore.Error
	if errors.As(err, &mailError) {
		return mailError.Error()
	}
	return "mail repository is unavailable"
}
