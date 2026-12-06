package maildns

import (
	"context"
	"strings"
	"sync"
)

// HostnameSource is where the mail host name comes from.
type HostnameSource int

const (
	HostnameSourceNone HostnameSource = iota
	HostnameSourceEnvironment
	HostnameSourceSettings
)

// MailHostname is the mail server's host name: the MX target of every domain, the EHLO and greeting name, and
// the name the listener's certificate covers. ORBIT_MAIL_HOSTNAME wins; else the name saved in Admin → Mail,
// which each server reloads every 60 s. One per server, shared by every part that needs the name.
type MailHostname struct {
	environment string
	// fallback is the greeting name while no host name is set: the public origin's host.
	fallback string
	mu       sync.RWMutex
	saved    string
}

// NewMailHostname returns the host name of a server. environment "" is none.
func NewMailHostname(environment, publicOrigin string) *MailHostname {
	rest := publicOrigin
	if _, after, ok := strings.Cut(publicOrigin, "://"); ok {
		rest = after
	}
	fallback := rest
	if i := strings.IndexAny(rest, ":/"); i >= 0 {
		fallback = rest[:i]
	}
	if fallback == "" {
		fallback = "localhost"
	}
	return &MailHostname{environment: environment, fallback: fallback}
}

// FixedHostname is a fixed name, as ORBIT_MAIL_HOSTNAME gives it ("" for none).
func FixedHostname(hostname string) *MailHostname { return NewMailHostname(hostname, "") }

// Get returns the host name; "" when none is set.
func (h *MailHostname) Get() string {
	if h.environment != "" {
		return h.environment
	}
	h.mu.RLock()
	defer h.mu.RUnlock()
	return h.saved
}

// Source tells where the name comes from.
func (h *MailHostname) Source() HostnameSource {
	switch {
	case h.environment != "":
		return HostnameSourceEnvironment
	case h.Get() != "":
		return HostnameSourceSettings
	default:
		return HostnameSourceNone
	}
}

// Greeting is the name the listener and provider intake greet with: the host name, else the public origin's
// host.
func (h *MailHostname) Greeting() string {
	if name := h.Get(); name != "" {
		return name
	}
	return h.fallback
}

// SetSaved sets the name saved in Admin ("" for none).
func (h *MailHostname) SetSaved(hostname string) {
	h.mu.Lock()
	h.saved = hostname
	h.mu.Unlock()
}

// SavedHostname reads the saved name: (*mailstore.Store).SavedMailHostname.
type SavedHostname interface {
	SavedMailHostname(ctx context.Context) (*string, error)
}

// Refresh reloads the saved name, unless the environment sets one.
func (h *MailHostname) Refresh(ctx context.Context, store SavedHostname) error {
	if h.environment != "" {
		return nil
	}
	saved, err := store.SavedMailHostname(ctx)
	if err != nil {
		return err
	}
	if saved == nil {
		h.SetSaved("")
	} else {
		h.SetSaved(*saved)
	}
	return nil
}

// ParseHostname is a host name an admin typed, lower-cased: 2 or more labels of 1–63 characters a–z 0–9 - that
// do not start or end with -, 253 characters at most. ok false: not valid.
func ParseHostname(value string) (string, bool) {
	host := asciiLower(strings.TrimRight(strings.TrimSpace(value), "."))
	labels := strings.Split(host, ".")
	if len(host) > 253 || len(labels) < 2 {
		return "", false
	}
	for _, label := range labels {
		if len(label) < 1 || len(label) > 63 || label[0] == '-' || label[len(label)-1] == '-' {
			return "", false
		}
		for i := 0; i < len(label); i++ {
			b := label[i]
			if !(b >= 'a' && b <= 'z' || b >= '0' && b <= '9' || b == '-') {
				return "", false
			}
		}
	}
	return host, true
}

func asciiLower(s string) string {
	b := []byte(s)
	for i, c := range b {
		if c >= 'A' && c <= 'Z' {
			b[i] = c + 32
		}
	}
	return string(b)
}
