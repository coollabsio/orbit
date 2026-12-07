package mailstore

// The SMTP listener's certificate from Admin → Mail (mail_certificate, one row):
// the ACME account, the active certificate, the pending order, the last result and the DNS provider for
// automatic DNS-01. The private keys and the provider's API token are sealed with the app key.

import (
	"bytes"
	"context"
	"database/sql"
	"encoding/base64"
	"encoding/json"
	"errors"
	"unicode/utf8"

	"github.com/coollabsio/orbit/server/internal/audit"
	"github.com/coollabsio/orbit/server/internal/platform/id"
	"github.com/coollabsio/orbit/server/internal/platform/secretbox"
	"github.com/coollabsio/orbit/server/internal/platform/timestamp"
)

const (
	acmeAccountAAD = "mail-acme-account"
	certKeyAAD     = "mail-cert"
	dnsTokenAAD    = "mail-dns-provider"
)

// ChallengeMethod is how the CA checked that Orbit controls the host name.
type ChallengeMethod string

const (
	ChallengeMethodHttp ChallengeMethod = "http"
	ChallengeMethodDns  ChallengeMethod = "dns"
)

func (m ChallengeMethod) AsStr() string { return string(m) }

func parseChallengeMethod(value string) (ChallengeMethod, error) {
	switch method := ChallengeMethod(value); method {
	case ChallengeMethodHttp, ChallengeMethodDns:
		return method, nil
	}
	return "", Invalid("method")
}

// PendingOrder is an ACME order that waits for its challenge. Method tells the variant: HTTP sets Token and
// KeyAuthorization, DNS sets Name (_acme-challenge.<host>) and Value (the TXT value).
type PendingOrder struct {
	Method           ChallengeMethod
	URL              string
	Hostname         string
	Token            string
	KeyAuthorization string
	Name             string
	Value            string
	StartedAt        timestamp.Millis
}

// DnsProviderKind is a DNS provider API that publishes the DNS-01 TXT record.
type DnsProviderKind string

const DnsProviderKindCloudflare DnsProviderKind = "cloudflare"

func (k DnsProviderKind) AsStr() string { return string(k) }

// DnsProvider is the provider, the zone of the mail host name there, and the API token (opened).
type DnsProvider struct {
	Kind DnsProviderKind
	// ZoneID is the zone's ID at the provider.
	ZoneID string
	// ZoneName is the zone's name from DNS, for the admin page.
	ZoneName *string
	Token    string
}

// IssuedCert is the active certificate, with its key opened.
type IssuedCert struct {
	// CertPEM is the chain, leaf first.
	CertPEM  string
	KeyPEM   string
	Hostname string
	// NotBefore and NotAfter are Unix seconds.
	NotBefore int64
	NotAfter  int64
	IssuedAt  timestamp.Millis
	Method    ChallengeMethod
	// Version is bumped for each new certificate; servers reload when it changes.
	Version int64
}

// NewCert is a certificate the CA just issued, to store.
type NewCert struct {
	CertPEM   string
	KeyPEM    string
	Hostname  string
	NotBefore int64
	NotAfter  int64
	Method    ChallengeMethod
}

// AccountCredentials is the ACME account as stored (the JSON of the account file): the account URL, the PKCS#8 DER of
// its P-256 key in base64url without padding, the directory URL, and the directory's URLs (old versions only).
type AccountCredentials struct {
	ID        string          `json:"id"`
	KeyPkcs8  string          `json:"key_pkcs8"`
	Directory *string         `json:"directory"`
	Urls      json.RawMessage `json:"urls,omitempty"`
}

// KeyDer is the account key's PKCS#8 DER.
func (c *AccountCredentials) KeyDer() ([]byte, error) {
	return base64.RawURLEncoding.DecodeString(c.KeyPkcs8)
}

func parseAccountCredentials(data []byte) (AccountCredentials, error) {
	var fields map[string]json.RawMessage
	if err := json.Unmarshal(data, &fields); err != nil {
		return AccountCredentials{}, err
	}
	if _, ok := fields["id"]; !ok {
		return AccountCredentials{}, errors.New("missing field `id`")
	}
	if _, ok := fields["key_pkcs8"]; !ok {
		return AccountCredentials{}, errors.New("missing field `key_pkcs8`")
	}
	var credentials AccountCredentials
	if err := json.Unmarshal(data, &credentials); err != nil {
		return AccountCredentials{}, err
	}
	if bytes.Equal(bytes.TrimSpace(credentials.Urls), []byte("null")) {
		credentials.Urls = nil
	}
	if _, err := credentials.KeyDer(); err != nil {
		return AccountCredentials{}, err
	}
	return credentials, nil
}

// AcmeAccount is the ACME account and the directory it belongs to.
type AcmeAccount struct {
	Directory   string
	Credentials AccountCredentials
}

// CertificateState is the whole mail_certificate row.
type CertificateState struct {
	Account       *AcmeAccount
	Issued        *IssuedCert
	Pending       *PendingOrder
	LastError     *string
	LastAttemptAt *timestamp.Millis
	Dns           *DnsProvider
	// DnsRecordID is the TXT record Orbit created at the provider and has not deleted yet.
	DnsRecordID *string
}

const clearOrder = "order_method = NULL, order_url = NULL, order_hostname = NULL, " +
	"http_token = NULL, http_key_authorization = NULL, dns_name = NULL, dns_value = NULL, " +
	"order_started_at = NULL"

// CertificateState is the row, with the keys opened.
func (s *Store) CertificateState(ctx context.Context) (CertificateState, error) {
	var (
		accountDirectory, certPEM, certHostname, method                   sql.NullString
		accountSealed, keySealed, dnsTokenSealed                          []byte
		notBefore, notAfter, issuedAt, version                            sql.NullInt64
		orderMethod, orderURL, orderHostname, httpToken, httpKeyAuth      sql.NullString
		dnsName, dnsValue, lastError, dnsProvider, dnsZoneID, dnsZoneName sql.NullString
		dnsRecordID                                                       sql.NullString
		orderStartedAt, lastAttemptAt                                     sql.NullInt64
	)
	err := s.database.Pool().QueryRowContext(ctx,
		"SELECT account_directory, account_sealed, cert_pem, key_sealed, cert_hostname, not_before, "+
			"not_after, issued_at, method, version, order_method, order_url, order_hostname, http_token, "+
			"http_key_authorization, dns_name, dns_value, order_started_at, last_error, last_attempt_at, "+
			"dns_provider, dns_zone_id, dns_zone_name, dns_token_sealed, dns_record_id "+
			"FROM mail_certificate WHERE id = 1").
		Scan(&accountDirectory, &accountSealed, &certPEM, &keySealed, &certHostname, &notBefore, &notAfter,
			&issuedAt, &method, &version, &orderMethod, &orderURL, &orderHostname, &httpToken, &httpKeyAuth,
			&dnsName, &dnsValue, &orderStartedAt, &lastError, &lastAttemptAt, &dnsProvider, &dnsZoneID,
			&dnsZoneName, &dnsTokenSealed, &dnsRecordID)
	if err != nil {
		return CertificateState{}, err
	}
	var state CertificateState
	// account_from_row
	if accountDirectory.Valid && accountSealed != nil {
		plain, err := secretbox.Open(&s.appKey, []byte(acmeAccountAAD), accountSealed)
		if err != nil {
			return CertificateState{}, ErrCrypto
		}
		credentials, err := parseAccountCredentials(plain)
		if err != nil {
			return CertificateState{}, ErrCrypto
		}
		state.Account = &AcmeAccount{Directory: accountDirectory.String, Credentials: credentials}
	}
	// issued_from_row
	if certPEM.Valid {
		if keySealed == nil || !certHostname.Valid || !notBefore.Valid || !notAfter.Valid || !issuedAt.Valid ||
			!method.Valid || !version.Valid {
			return CertificateState{}, errors.New("mail_certificate: an issued column is NULL")
		}
		key, err := secretbox.Open(&s.appKey, []byte(certKeyAAD), keySealed)
		if err != nil || !utf8.Valid(key) {
			return CertificateState{}, ErrCrypto
		}
		parsed, err := parseChallengeMethod(method.String)
		if err != nil {
			return CertificateState{}, err
		}
		state.Issued = &IssuedCert{CertPEM: certPEM.String, KeyPEM: string(key), Hostname: certHostname.String,
			NotBefore: notBefore.Int64, NotAfter: notAfter.Int64, IssuedAt: timestamp.Millis(issuedAt.Int64),
			Method: parsed, Version: version.Int64}
	}
	// pending_from_row
	if orderMethod.Valid {
		parsed, err := parseChallengeMethod(orderMethod.String)
		if err != nil {
			return CertificateState{}, err
		}
		if !orderURL.Valid || !orderHostname.Valid || !orderStartedAt.Valid {
			return CertificateState{}, errors.New("mail_certificate: an order column is NULL")
		}
		order := &PendingOrder{Method: parsed, URL: orderURL.String, Hostname: orderHostname.String,
			StartedAt: timestamp.Millis(orderStartedAt.Int64)}
		if parsed == ChallengeMethodHttp {
			if !httpToken.Valid || !httpKeyAuth.Valid {
				return CertificateState{}, errors.New("mail_certificate: an HTTP-01 column is NULL")
			}
			order.Token, order.KeyAuthorization = httpToken.String, httpKeyAuth.String
		} else {
			if !dnsName.Valid || !dnsValue.Valid {
				return CertificateState{}, errors.New("mail_certificate: a DNS-01 column is NULL")
			}
			order.Name, order.Value = dnsName.String, dnsValue.String
		}
		state.Pending = order
	}
	if lastError.Valid {
		state.LastError = &lastError.String
	}
	state.LastAttemptAt = millisPtr(lastAttemptAt)
	// dns_from_row
	if dnsProvider.Valid {
		if dnsTokenSealed == nil || !dnsZoneID.Valid {
			return CertificateState{}, errors.New("mail_certificate: a DNS provider column is NULL")
		}
		token, err := secretbox.Open(&s.appKey, []byte(dnsTokenAAD), dnsTokenSealed)
		if err != nil || !utf8.Valid(token) {
			return CertificateState{}, ErrCrypto
		}
		if dnsProvider.String != string(DnsProviderKindCloudflare) {
			return CertificateState{}, Invalid("dns_provider")
		}
		provider := &DnsProvider{Kind: DnsProviderKindCloudflare, ZoneID: dnsZoneID.String, Token: string(token)}
		if dnsZoneName.Valid {
			provider.ZoneName = &dnsZoneName.String
		}
		state.Dns = provider
	}
	if dnsRecordID.Valid {
		state.DnsRecordID = &dnsRecordID.String
	}
	return state, nil
}

// SetDnsProvider stores the DNS provider for automatic DNS-01 (it replaces an earlier one), and forgets a TXT
// record of the old provider.
func (s *Store) SetDnsProvider(ctx context.Context, provider *DnsProvider, actorID *id.ID, requestID string,
	now timestamp.Millis) error {
	sealed, err := secretbox.Seal(&s.appKey, []byte(dnsTokenAAD), []byte(provider.Token))
	if err != nil {
		return ErrCrypto
	}
	tx, err := s.database.ImmediateTransaction(ctx)
	if err != nil {
		return err
	}
	defer tx.Rollback()
	if _, err := tx.ExecContext(ctx,
		"UPDATE mail_certificate SET dns_provider = $1, dns_zone_id = $2, dns_zone_name = $3, "+
			"dns_token_sealed = $4, dns_record_id = NULL WHERE id = 1",
		string(provider.Kind), provider.ZoneID, provider.ZoneName, sealed); err != nil {
		return err
	}
	if err := audit.RecordGlobal(ctx, tx, audit.Entry{ActorID: actorID, Action: "instance.mail_dns_provider_set",
		Outcome: audit.Success, ResourceType: "installation", RequestID: requestID,
		Metadata: map[string]any{"provider": string(provider.Kind), "zone_id": provider.ZoneID,
			"zone_name": provider.ZoneName}, Now: now}); err != nil {
		return err
	}
	return tx.Commit()
}

// ClearDnsProvider removes the DNS provider and its token.
func (s *Store) ClearDnsProvider(ctx context.Context, actorID *id.ID, requestID string, now timestamp.Millis) error {
	tx, err := s.database.ImmediateTransaction(ctx)
	if err != nil {
		return err
	}
	defer tx.Rollback()
	if _, err := tx.ExecContext(ctx,
		"UPDATE mail_certificate SET dns_provider = NULL, dns_zone_id = NULL, dns_zone_name = NULL, "+
			"dns_token_sealed = NULL, dns_record_id = NULL WHERE id = 1"); err != nil {
		return err
	}
	if err := audit.RecordGlobal(ctx, tx, audit.Entry{ActorID: actorID,
		Action: "instance.mail_dns_provider_removed", Outcome: audit.Success, ResourceType: "installation",
		RequestID: requestID, Metadata: map[string]any{}, Now: now}); err != nil {
		return err
	}
	return tx.Commit()
}

// SavedMailHostname is the host name saved in Admin → Mail.
func (s *Store) SavedMailHostname(ctx context.Context) (*string, error) {
	var hostname sql.NullString
	if err := s.database.Pool().QueryRowContext(ctx,
		"SELECT mail_hostname FROM instance_settings WHERE id = 1").Scan(&hostname); err != nil {
		return nil, err
	}
	if !hostname.Valid {
		return nil, nil
	}
	return &hostname.String, nil
}

// SetMailHostname saves (or removes, nil) the host name, and drops a pending certificate order for another name.
func (s *Store) SetMailHostname(ctx context.Context, hostname *string, actorID *id.ID, requestID string,
	now timestamp.Millis) error {
	tx, err := s.database.ImmediateTransaction(ctx)
	if err != nil {
		return err
	}
	defer tx.Rollback()
	var previous sql.NullString
	if err := tx.QueryRowContext(ctx, "SELECT mail_hostname FROM instance_settings WHERE id = 1").
		Scan(&previous); err != nil {
		return err
	}
	if _, err := tx.ExecContext(ctx, "UPDATE instance_settings SET mail_hostname = $1 WHERE id = 1",
		hostname); err != nil {
		return err
	}
	if _, err := tx.ExecContext(ctx, "UPDATE mail_certificate SET "+clearOrder+
		" WHERE id = 1 AND order_hostname IS DISTINCT FROM $1", hostname); err != nil {
		return err
	}
	action := "instance.mail_hostname_removed"
	if hostname != nil {
		action = "instance.mail_hostname_set"
	}
	var previousValue *string
	if previous.Valid {
		previousValue = &previous.String
	}
	if err := audit.RecordGlobal(ctx, tx, audit.Entry{ActorID: actorID, Action: action, Outcome: audit.Success,
		ResourceType: "installation", RequestID: requestID,
		Metadata: map[string]any{"previous": previousValue, "hostname": hostname}, Now: now}); err != nil {
		return err
	}
	return tx.Commit()
}

// SetDnsRecordID remembers (or forgets, nil) the TXT record Orbit created at the DNS provider.
func (s *Store) SetDnsRecordID(ctx context.Context, recordID *string) error {
	return s.certificateUpdate(ctx, "UPDATE mail_certificate SET dns_record_id = $1 WHERE id = 1", recordID)
}

// ForgetDnsRecordID forgets a deleted TXT record, unless a newer order stored its own record since.
func (s *Store) ForgetDnsRecordID(ctx context.Context, recordID string) error {
	return s.certificateUpdate(ctx,
		"UPDATE mail_certificate SET dns_record_id = NULL WHERE id = 1 AND dns_record_id = $1", recordID)
}

// CertificateVersion is the version of the active certificate (0: none yet). Cheap: each server polls it.
func (s *Store) CertificateVersion(ctx context.Context) (int64, error) {
	var version int64
	err := s.database.Pool().QueryRowContext(ctx, "SELECT version FROM mail_certificate WHERE id = 1").Scan(&version)
	return version, err
}

// HttpChallenge is the key authorization of the pending HTTP-01 order with token; nil when there is none.
func (s *Store) HttpChallenge(ctx context.Context, token string) (*string, error) {
	var keyAuthorization string
	err := s.database.Pool().QueryRowContext(ctx,
		"SELECT http_key_authorization FROM mail_certificate "+
			"WHERE id = 1 AND order_method = 'http' AND http_token = $1", token).Scan(&keyAuthorization)
	if errors.Is(err, sql.ErrNoRows) {
		return nil, nil
	}
	if err != nil {
		return nil, err
	}
	return &keyAuthorization, nil
}

// SaveAcmeAccount stores the ACME account of directory, sealed.
func (s *Store) SaveAcmeAccount(ctx context.Context, directory string, credentials *AccountCredentials) error {
	plain, err := json.Marshal(credentials)
	if err != nil {
		return ErrCrypto
	}
	sealed, err := secretbox.Seal(&s.appKey, []byte(acmeAccountAAD), plain)
	if err != nil {
		return ErrCrypto
	}
	return s.certificateUpdate(ctx,
		"UPDATE mail_certificate SET account_directory = $1, account_sealed = $2 WHERE id = 1", directory, sealed)
}

// SetPendingOrder replaces the pending order (an older one is dropped: its token stops answering).
func (s *Store) SetPendingOrder(ctx context.Context, order *PendingOrder) error {
	var token, keyAuthorization, name, value *string
	if order.Method == ChallengeMethodHttp {
		token, keyAuthorization = &order.Token, &order.KeyAuthorization
	} else {
		name, value = &order.Name, &order.Value
	}
	return s.certificateUpdate(ctx,
		"UPDATE mail_certificate SET order_method = $1, order_url = $2, order_hostname = $3, "+
			"http_token = $4, http_key_authorization = $5, dns_name = $6, dns_value = $7, "+
			"order_started_at = $8, last_error = NULL, last_attempt_at = $8 WHERE id = 1",
		string(order.Method), order.URL, order.Hostname, token, keyAuthorization, name, value,
		int64(order.StartedAt))
}

// EndPendingOrder drops the pending order; with errorText, records why it failed.
func (s *Store) EndPendingOrder(ctx context.Context, errorText *string, now timestamp.Millis) error {
	var attempt *int64
	if errorText != nil {
		at := int64(now)
		attempt = &at
	}
	return s.certificateUpdate(ctx, "UPDATE mail_certificate SET "+clearOrder+", last_error = $1, "+
		"last_attempt_at = COALESCE($2, last_attempt_at) WHERE id = 1", errorText, attempt)
}

// StoreCertificate stores a new certificate, ends the pending order and bumps the version; returns the new
// version.
func (s *Store) StoreCertificate(ctx context.Context, cert *NewCert, actorID *id.ID, requestID string,
	now timestamp.Millis) (int64, error) {
	keySealed, err := secretbox.Seal(&s.appKey, []byte(certKeyAAD), []byte(cert.KeyPEM))
	if err != nil {
		return 0, ErrCrypto
	}
	tx, err := s.database.ImmediateTransaction(ctx)
	if err != nil {
		return 0, err
	}
	defer tx.Rollback()
	var version int64
	if err := tx.QueryRowContext(ctx,
		"UPDATE mail_certificate SET cert_pem = $1, key_sealed = $2, cert_hostname = $3, "+
			"not_before = $4, not_after = $5, issued_at = $6, method = $7, version = version + 1, "+
			clearOrder+", last_error = NULL, last_attempt_at = $6 WHERE id = 1 RETURNING version",
		cert.CertPEM, keySealed, cert.Hostname, cert.NotBefore, cert.NotAfter, int64(now),
		string(cert.Method)).Scan(&version); err != nil {
		return 0, err
	}
	if err := audit.RecordGlobal(ctx, tx, audit.Entry{ActorID: actorID, Action: "instance.mail_certificate_issued",
		Outcome: audit.Success, ResourceType: "installation", RequestID: requestID,
		Metadata: map[string]any{"hostname": cert.Hostname, "method": string(cert.Method),
			"not_after": cert.NotAfter}, Now: now}); err != nil {
		return 0, err
	}
	return version, tx.Commit()
}

// certificateUpdate runs one statement in its own write transaction.
func (s *Store) certificateUpdate(ctx context.Context, query string, args ...any) error {
	tx, err := s.database.ImmediateTransaction(ctx)
	if err != nil {
		return err
	}
	defer tx.Rollback()
	if _, err := tx.ExecContext(ctx, query, args...); err != nil {
		return err
	}
	return tx.Commit()
}
