package mailcert

// The ACME side of the certificate service, on golang.org/x/crypto/acme with instant-acme's stored formats: the
// account (AccountCredentials JSON: the account URL, the PKCS#8 DER of its P-256 key in base64url, the directory),
// the order (its URL), the key of a certificate (a new P-256 key, PKCS#8 PEM "PRIVATE KEY", as rcgen writes it) and
// the chain (PEM, leaf first). The failure texts follow instant-acme's Display, so last_error reads the same.

import (
	"context"
	"crypto/ecdsa"
	"crypto/elliptic"
	"crypto/rand"
	"crypto/x509"
	"encoding/base64"
	"encoding/pem"
	"errors"
	"fmt"
	"strings"
	"time"

	"golang.org/x/crypto/acme"

	"github.com/coollabsio/orbit/server/internal/mailstore"
)

type acmeClient = acme.Client

const (
	statusValid   = acme.StatusValid
	statusReady   = acme.StatusReady
	statusInvalid = acme.StatusInvalid
)

// challengeKind is a challenge type and its name in instant-acme's Debug ({challenge_type:?}).
type challengeKind struct{ wire, debug string }

var (
	challengeHttp01 = challengeKind{"http-01", "Http01"}
	challengeDns01  = challengeKind{"dns-01", "Dns01"}
)

func dnsIdentifier(hostname string) []acme.AuthzID {
	return []acme.AuthzID{{Type: "dns", Value: hostname}}
}

// account is the stored ACME account for the configured directory, or a new one (saved).
func (c *MailCertificates) account(ctx context.Context) (*acmeClient, error) {
	state, err := c.mail.CertificateState(ctx)
	if err != nil {
		return nil, err
	}
	client := &acme.Client{DirectoryURL: c.directory, HTTPClient: c.http, UserAgent: c.userAgent}
	if stored := state.Account; stored != nil && stored.Directory == c.directory {
		der, err := stored.Credentials.KeyDer()
		if err != nil {
			return nil, acmeFailure("invalid key bytes")
		}
		key, err := x509.ParsePKCS8PrivateKey(der)
		ecKey, ok := key.(*ecdsa.PrivateKey)
		if err != nil || !ok || ecKey.Curve != elliptic.P256() {
			return nil, acmeFailure("invalid key bytes")
		}
		client.Key, client.KID = ecKey, acme.KeyID(stored.Credentials.ID)
		// instant-acme reads the directory when it loads the credentials.
		if _, err := client.Discover(ctx); err != nil {
			return nil, acmeErr(err)
		}
		return client, nil
	}
	key, err := ecdsa.GenerateKey(elliptic.P256(), rand.Reader)
	if err != nil {
		return nil, acmeFailure("cryptographic operation failed")
	}
	der, err := x509.MarshalPKCS8PrivateKey(key)
	if err != nil {
		return nil, acmeFailure("cryptographic operation failed")
	}
	client.Key = key
	account, err := client.Register(ctx, &acme.Account{}, acme.AcceptTOS)
	if err != nil {
		return nil, acmeErr(err)
	}
	directory := c.directory
	credentials := mailstore.AccountCredentials{ID: account.URI, KeyPkcs8: base64.RawURLEncoding.EncodeToString(der),
		Directory: &directory}
	if err := c.mail.SaveAcmeAccount(ctx, c.directory, &credentials); err != nil {
		return nil, err
	}
	return client, nil
}

// firstAuthorization is the order's first authorization.
func firstAuthorization(ctx context.Context, client *acmeClient, order *acme.Order) (*acme.Authorization, error) {
	if len(order.AuthzURLs) == 0 {
		return nil, acmeFailure("the order has no authorization")
	}
	authorization, err := client.GetAuthorization(ctx, order.AuthzURLs[0])
	if err != nil {
		return nil, acmeErr(err)
	}
	return authorization, nil
}

func findChallenge(authorization *acme.Authorization, kind challengeKind) *acme.Challenge {
	for _, challenge := range authorization.Challenges {
		if challenge.Type == kind.wire {
			return challenge
		}
	}
	return nil
}

// readyChallenge tells the CA that the order's challenge of kind is in place.
func readyChallenge(ctx context.Context, client *acmeClient, orderURL string, kind challengeKind) error {
	order, err := client.GetOrder(ctx, orderURL)
	if err != nil {
		return acmeErr(err)
	}
	authorization, err := firstAuthorization(ctx, client, order)
	if err != nil {
		return err
	}
	if authorization.Status == statusValid {
		return nil
	}
	challenge := findChallenge(authorization, kind)
	if challenge == nil {
		return acmeFailure(fmt.Sprintf("the CA offers no %s challenge", kind.debug))
	}
	if _, err := client.Accept(ctx, challenge); err != nil {
		return acmeErr(err)
	}
	return nil
}

// retrying is instant-acme's RetryPolicy (500 ms, backoff 1.5, a 60 s timeout) as Order::poll_ready uses it.
type retrying struct {
	delay    time.Duration
	deadline time.Time
}

func newRetrying() *retrying {
	return &retrying{delay: 500 * time.Millisecond, deadline: time.Now().Add(validationTimeout)}
}

// wait sleeps the delay, grows it, and fails when the next wait would pass the deadline.
func (r *retrying) wait(ctx context.Context) error {
	select {
	case <-ctx.Done():
		return ctx.Err()
	case <-time.After(r.delay):
	}
	r.delay = time.Duration(float64(r.delay) * 1.5)
	if time.Now().Add(r.delay).After(r.deadline) {
		return acmeFailure("timed out waiting for an order update")
	}
	return nil
}

// pollReady is Order::poll_ready: the order's status once it is ready or invalid; an order error fails.
func pollReady(ctx context.Context, client *acmeClient, orderURL string) (string, error) {
	retries := newRetrying()
	for {
		if err := retries.wait(ctx); err != nil {
			return "", err
		}
		order, err := client.GetOrder(ctx, orderURL)
		if err != nil {
			return "", acmeErr(err)
		}
		if order.Error != nil {
			return "", acmeFailure(problemText(order.Error))
		}
		if order.Status == statusReady || order.Status == statusInvalid {
			return order.Status, nil
		}
	}
}

// validationProblem is the CA's reason for an invalid order: the error of its failed challenge.
func validationProblem(ctx context.Context, client *acmeClient, orderURL string) string {
	if order, err := client.GetOrder(ctx, orderURL); err == nil && len(order.AuthzURLs) > 0 {
		if authorization, err := client.GetAuthorization(ctx, order.AuthzURLs[0]); err == nil {
			for _, challenge := range authorization.Challenges {
				if challenge.Error != nil {
					return "the CA could not validate the challenge: " + errorText(challenge.Error)
				}
			}
		}
	}
	return "the CA could not validate the challenge"
}

// finalize is Order::finalize then poll_certificate: a CSR for the order's names with a new P-256 key, then the
// chain. Returns the chain and the key as PEM.
func finalize(ctx context.Context, client *acmeClient, orderURL string) (certPEM, keyPEM string, err error) {
	order, err := client.GetOrder(ctx, orderURL)
	if err != nil {
		return "", "", acmeErr(err)
	}
	names := make([]string, 0, len(order.Identifiers))
	for _, identifier := range order.Identifiers {
		names = append(names, identifier.Value)
	}
	key, err := ecdsa.GenerateKey(elliptic.P256(), rand.Reader)
	if err != nil {
		return "", "", acmeFailure("cryptographic operation failed")
	}
	csr, err := x509.CreateCertificateRequest(rand.Reader, &x509.CertificateRequest{DNSNames: names}, key)
	if err != nil {
		return "", "", acmeFailure(err.Error())
	}
	der, err := x509.MarshalPKCS8PrivateKey(key)
	if err != nil {
		return "", "", acmeFailure("cryptographic operation failed")
	}
	issueCtx, cancel := context.WithTimeout(ctx, validationTimeout)
	defer cancel()
	chain, _, err := client.CreateCertFromOrder(issueCtx, order, csr, true)
	if err != nil {
		var orderError *acme.OrderError
		switch {
		case errors.As(err, &orderError) && orderError.Problem != nil:
			return "", "", acmeFailure(problemText(orderError.Problem))
		case errors.As(err, &orderError):
			return "", "", acmeFailure("missing data: invalid order state")
		case issueCtx.Err() != nil && ctx.Err() == nil:
			return "", "", acmeFailure("timed out waiting for an order update")
		}
		return "", "", acmeErr(err)
	}
	var b strings.Builder
	for _, cert := range chain {
		b.Write(pem.EncodeToMemory(&pem.Block{Type: "CERTIFICATE", Bytes: cert}))
	}
	return b.String(), string(pem.EncodeToMemory(&pem.Block{Type: "PRIVATE KEY", Bytes: der})), nil
}

// acmeErr is Failure::Acme of an ACME client error.
func acmeErr(err error) error { return acmeFailure(errorText(err)) }

// errorText is instant_acme::Error's Display: a problem document reads "API error: …".
func errorText(err error) string {
	var problem *acme.Error
	if errors.As(err, &problem) {
		return problemText(problem)
	}
	return err.Error()
}

// problemText is instant_acme::Problem's Display.
func problemText(problem *acme.Error) string {
	var b strings.Builder
	b.WriteString("API error")
	if problem.Detail != "" {
		b.WriteString(": " + problem.Detail)
	}
	if problem.ProblemType != "" {
		b.WriteString(" (" + problem.ProblemType + ")")
	}
	if count := len(problem.Subproblems); count > 0 {
		fmt.Fprintf(&b, ": %d subproblems: ", count)
		for i, sub := range problem.Subproblems {
			if sub.Identifier != nil {
				b.WriteString(`for "` + sub.Identifier.Value + `"`)
			}
			if sub.Detail != "" {
				b.WriteString(": " + sub.Detail)
			}
			if sub.Type != "" {
				b.WriteString(" (" + sub.Type + ")")
			}
			if i != count-1 {
				b.WriteString(", ")
			}
		}
	}
	return b.String()
}
