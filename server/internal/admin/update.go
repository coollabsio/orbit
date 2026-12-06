package admin

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"log/slog"
	"net/http"
	"strconv"
	"strings"
	"sync"
	"time"
)

// VersionURL is the latest release: {"version": "0.5.0"}, kept in the coollabs-cdn repository at
// json/orbit/version.json.
const VersionURL = "https://cdn.coollabs.io/orbit/version.json"

const (
	// How long an answer is kept before the next request asks again.
	updateCacheFor = 24 * time.Hour
	// A failure (CDN down, timeout) is kept for a shorter time, so one error does not hide an update for a day.
	updateRetryAfter = time.Hour
	// version.json has a few dozen bytes: a larger answer is refused before it fills the memory.
	maxVersionAnswerBytes = 4 * 1024
)

// UpdateCheck asks the coolLabs CDN for the latest Orbit release, at most once a day (once an
// hour after a failure). The request runs when an admin asks; there is no background loop.
type UpdateCheck struct {
	url     string
	running string
	client  *http.Client

	mu     sync.Mutex
	until  time.Time
	cached *semver
	asked  bool
}

// NewUpdateCheck checks url; running is the version this server runs.
func NewUpdateCheck(url, running string) *UpdateCheck {
	return &UpdateCheck{url: url, running: running, client: &http.Client{
		Timeout:       5 * time.Second,
		CheckRedirect: func(*http.Request, []*http.Request) error { return http.ErrUseLastResponse },
	}}
}

// NewerVersion is the latest release when it is newer than this server; "" when it is not, or the CDN did not
// answer.
func (u *UpdateCheck) NewerVersion(ctx context.Context) string {
	u.mu.Lock()
	defer u.mu.Unlock()
	if !u.asked || !time.Now().Before(u.until) {
		u.cached = u.fetch(ctx)
		keep := updateRetryAfter
		if u.cached != nil {
			keep = updateCacheFor
		}
		u.asked, u.until = true, time.Now().Add(keep)
	}
	if u.cached == nil {
		return ""
	}
	running, ok := parseSemver(u.running)
	if !ok || u.cached.compare(running) <= 0 {
		return ""
	}
	return u.cached.String()
}

func (u *UpdateCheck) fetch(ctx context.Context) *semver {
	version, err := u.ask(ctx)
	if err != nil {
		slog.Warn("the update check could not read the latest Orbit version", "error", err.Error())
		return nil
	}
	parsed, ok := parseSemver(strings.TrimLeft(strings.TrimSpace(version), "v"))
	if !ok {
		slog.Warn("the update check got a version that is not semver", "version", version)
		return nil
	}
	return &parsed
}

func (u *UpdateCheck) ask(ctx context.Context) (string, error) {
	request, err := http.NewRequestWithContext(ctx, http.MethodGet, u.url, nil)
	if err != nil {
		return "", err
	}
	request.Header.Set("User-Agent", "orbit/"+u.running)
	response, err := u.client.Do(request)
	if err != nil {
		return "", err
	}
	defer response.Body.Close()
	if response.StatusCode >= 400 {
		return "", fmt.Errorf("HTTP status %d", response.StatusCode)
	}
	body, err := io.ReadAll(io.LimitReader(response.Body, maxVersionAnswerBytes+1))
	if err != nil {
		return "", err
	}
	if len(body) > maxVersionAnswerBytes {
		return "", fmt.Errorf("the answer is larger than %d bytes", maxVersionAnswerBytes)
	}
	var file struct {
		Version *string `json:"version"`
	}
	if err := json.Unmarshal(body, &file); err != nil {
		return "", err
	}
	if file.Version == nil {
		return "", errors.New("missing field `version`")
	}
	return *file.Version, nil
}

// semver is a semantic version as the semver crate parses and orders it.
type semver struct {
	major, minor, patch uint64
	pre, build          string
}

func parseSemver(text string) (semver, bool) {
	var v semver
	rest := text
	if i := strings.IndexByte(rest, '+'); i >= 0 {
		v.build, rest = rest[i+1:], rest[:i]
		if !validIdentifiers(v.build, false) {
			return v, false
		}
	}
	if i := strings.IndexByte(rest, '-'); i >= 0 {
		v.pre, rest = rest[i+1:], rest[:i]
		if !validIdentifiers(v.pre, true) {
			return v, false
		}
	}
	parts := strings.Split(rest, ".")
	if len(parts) != 3 {
		return v, false
	}
	numbers := []*uint64{&v.major, &v.minor, &v.patch}
	for i, part := range parts {
		if !numeric(part) || (len(part) > 1 && part[0] == '0') {
			return v, false
		}
		n, err := strconv.ParseUint(part, 10, 64)
		if err != nil {
			return v, false
		}
		*numbers[i] = n
	}
	return v, true
}

func numeric(s string) bool {
	if s == "" {
		return false
	}
	for _, c := range s {
		if c < '0' || c > '9' {
			return false
		}
	}
	return true
}

func validIdentifiers(text string, pre bool) bool {
	for _, part := range strings.Split(text, ".") {
		if part == "" {
			return false
		}
		for _, c := range part {
			if !(c >= '0' && c <= '9' || c >= 'a' && c <= 'z' || c >= 'A' && c <= 'Z' || c == '-') {
				return false
			}
		}
		if pre && numeric(part) && len(part) > 1 && part[0] == '0' {
			return false
		}
	}
	return true
}

func (v semver) String() string {
	s := fmt.Sprintf("%d.%d.%d", v.major, v.minor, v.patch)
	if v.pre != "" {
		s += "-" + v.pre
	}
	if v.build != "" {
		s += "+" + v.build
	}
	return s
}

// compare orders like semver::Version: numbers, then a pre-release before the release, then the build.
func (v semver) compare(o semver) int {
	for _, pair := range [][2]uint64{{v.major, o.major}, {v.minor, o.minor}, {v.patch, o.patch}} {
		if pair[0] != pair[1] {
			if pair[0] < pair[1] {
				return -1
			}
			return 1
		}
	}
	if c := compareIdentifiers(v.pre, o.pre, true); c != 0 {
		return c
	}
	return compareIdentifiers(v.build, o.build, false)
}

func compareIdentifiers(a, b string, pre bool) int {
	if a == b {
		return 0
	}
	if a == "" {
		if pre {
			return 1 // a release is newer than its pre-release
		}
		return -1
	}
	if b == "" {
		if pre {
			return -1
		}
		return 1
	}
	left, right := strings.Split(a, "."), strings.Split(b, ".")
	for i := 0; i < len(left) && i < len(right); i++ {
		l, r := left[i], right[i]
		ln, rn := numeric(l), numeric(r)
		switch {
		case ln && rn:
			if len(l) != len(r) {
				return cmp(len(l), len(r))
			}
			if l != r {
				return strings.Compare(l, r)
			}
		case ln:
			return -1
		case rn:
			return 1
		case l != r:
			return strings.Compare(l, r)
		}
	}
	return cmp(len(left), len(right))
}

func cmp(a, b int) int {
	switch {
	case a < b:
		return -1
	case a > b:
		return 1
	}
	return 0
}
