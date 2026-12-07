package mailcert

import (
	"errors"
	"net/http"
	"unicode"

	"github.com/coollabsio/orbit/server/internal/mailstore"
)

// ErrorKind is the variant of CertificateError.
type ErrorKind int

const (
	KindFromEnvironment ErrorKind = iota
	KindHostnameRequired
	KindNoDnsOrder
	KindDnsRecordNotFound
	KindBusy
	// KindDnsProviderRejected: Text says why, for the admin page.
	KindDnsProviderRejected
	KindHostnameFromEnvironment
	KindHostnameInvalid
	// KindMail: Err is the MailError (a *mailstore.Error or a database error).
	KindMail
)

// CertificateError is why a certificate action was refused.
type CertificateError struct {
	Kind ErrorKind
	Text string
	Err  error
}

func (e *CertificateError) Error() string {
	switch e.Kind {
	case KindFromEnvironment:
		return "the certificate comes from ORBIT_MAIL_TLS_CERT and ORBIT_MAIL_TLS_KEY"
	case KindHostnameRequired:
		return "no mail host name is set"
	case KindNoDnsOrder:
		return "no DNS-01 order is pending"
	case KindDnsRecordNotFound:
		return "the TXT record is not there yet"
	case KindBusy:
		return "another certificate request runs on this server"
	case KindDnsProviderRejected:
		return e.Text
	case KindHostnameFromEnvironment:
		return "ORBIT_MAIL_HOSTNAME sets the host name"
	case KindHostnameInvalid:
		return "the host name is not valid"
	default:
		return mailErrorText(e.Err)
	}
}

func (e *CertificateError) Unwrap() error { return e.Err }

// Is matches the kind, so errors.Is(err, ErrBusy) works.
func (e *CertificateError) Is(target error) bool {
	t, ok := target.(*CertificateError)
	return ok && t.Kind == e.Kind && e.Kind != KindMail && e.Kind != KindDnsProviderRejected
}

var (
	ErrFromEnvironment         = &CertificateError{Kind: KindFromEnvironment}
	ErrHostnameRequired        = &CertificateError{Kind: KindHostnameRequired}
	ErrNoDnsOrder              = &CertificateError{Kind: KindNoDnsOrder}
	ErrDnsRecordNotFound       = &CertificateError{Kind: KindDnsRecordNotFound}
	ErrBusy                    = &CertificateError{Kind: KindBusy}
	ErrHostnameFromEnvironment = &CertificateError{Kind: KindHostnameFromEnvironment}
	ErrHostnameInvalid         = &CertificateError{Kind: KindHostnameInvalid}
)

func dnsProviderRejected(text string) *CertificateError {
	return &CertificateError{Kind: KindDnsProviderRejected, Text: text}
}

// mailErr wraps a MailError as CertificateError::Mail; nil stays nil, a CertificateError stays as it is.
func mailErr(err error) error {
	if err == nil {
		return nil
	}
	var certificateError *CertificateError
	if errors.As(err, &certificateError) {
		return err
	}
	return &CertificateError{Kind: KindMail, Err: err}
}

// Refusal is mail_routes::certificate::refused for every kind but KindMail (map Err with the mail problem) and
// KindDnsProviderRejected (422 dns_provider_rejected, title "DNS provider refused", detail Text): the status, the
// code and the detail of the problem, whose title is "Certificate request refused".
func (e *CertificateError) Refusal() (status int, code, detail string) {
	switch e.Kind {
	case KindFromEnvironment:
		return http.StatusConflict, "certificate_from_environment",
			"The certificate comes from ORBIT_MAIL_TLS_CERT and ORBIT_MAIL_TLS_KEY. Remove them to let Orbit get one."
	case KindHostnameRequired:
		return http.StatusUnprocessableEntity, "hostname_required",
			"A certificate needs the mail server's host name. Set it in Admin → Mail."
	case KindNoDnsOrder:
		return http.StatusConflict, "no_dns_order", "No DNS check waits. Start one with the DNS method first."
	case KindDnsRecordNotFound:
		return http.StatusConflict, "dns_record_not_found",
			"The TXT record is not visible yet. Add it, wait a few minutes for DNS, then verify again."
	case KindBusy:
		return http.StatusConflict, "certificate_busy", "A certificate request runs already. Wait for it to end."
	case KindHostnameFromEnvironment:
		return http.StatusConflict, "hostname_from_environment",
			"ORBIT_MAIL_HOSTNAME sets the host name. Remove it to set the name here."
	case KindHostnameInvalid:
		return http.StatusUnprocessableEntity, "hostname_invalid", "Enter a host name such as mx.example.com."
	case KindDnsProviderRejected:
		return http.StatusUnprocessableEntity, "dns_provider_rejected", e.Text
	}
	return http.StatusInternalServerError, "", ""
}

// acmeFailureError is Failure::Acme: a text kept in last_error.
type acmeFailureError struct{ text string }

func (e *acmeFailureError) Error() string { return e.text }

func acmeFailure(text string) error { return &acmeFailureError{text: text} }

// failureText is the text of a Failure: the ACME text, or the MailError's Display.
func failureText(err error) string {
	var failure *acmeFailureError
	if errors.As(err, &failure) {
		return failure.text
	}
	return mailErrorText(err)
}

// mailErrorText is MailError's Display: a database error is MailError::Unavailable.
func mailErrorText(err error) string {
	var mailError *mailstore.Error
	if errors.As(err, &mailError) {
		return mailError.Error()
	}
	return "mail repository is unavailable"
}

// isRustWhitespace reports the White_Space property.
func isRustWhitespace(r rune) bool { return unicode.Is(unicode.White_Space, r) }
