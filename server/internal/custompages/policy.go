package custompages

import (
	"context"
	"net/http"
	"slices"
	"strings"

	"github.com/coollabsio/orbit/server/internal/platform/config"
	"github.com/coollabsio/orbit/server/internal/session"
)

// The policy modes (CustomPageMode).
const (
	ModeAny    = "any"
	ModeListed = "listed"
	ModeOff    = "off"
)

// PolicyView is the policy as the API shows it (CustomPagePolicy).
type PolicyView struct {
	// any, listed or off.
	Mode string `json:"mode"`
	// The listed origins: the ones the listed mode allows. Admin keeps them in the other modes too.
	Origins []string `json:"origins"`
}

// Policy is the policy in force: ORBIT_FRAME_ORIGINS, or the one saved in Admin. Every
// read goes to the database, so all servers use a saved change at once.
func (s *Store) Policy(ctx context.Context) (config.FramePolicy, error) {
	if s.environment != nil {
		return *s.environment, nil
	}
	saved, err := s.saved(ctx)
	if err != nil {
		return config.FramePolicy{}, err
	}
	switch saved.Mode {
	case ModeAny:
		return config.FramePolicy{Mode: ModeAny}, nil
	case ModeOff:
		return config.FramePolicy{Mode: ModeOff}, nil
	}
	return config.FramePolicy{Mode: ModeListed, Origins: saved.Origins}, nil
}

// saved is the policy saved in Admin. Origins were checked when saved; one that no longer parses is skipped.
func (s *Store) saved(ctx context.Context) (PolicyView, error) {
	var mode, origins string
	if err := s.db.Pool().QueryRowContext(ctx,
		"SELECT custom_page_mode, frame_origins FROM instance_settings WHERE id = 1").Scan(&mode, &origins); err != nil {
		return PolicyView{}, err
	}
	view := PolicyView{Mode: ModeAny, Origins: []string{}}
	switch mode {
	case ModeListed, ModeOff:
		view.Mode = mode
	}
	for _, line := range lines(origins) {
		if origin, ok := config.FrameOrigin(line); ok {
			view.Origins = append(view.Origins, origin)
		}
	}
	return view, nil
}

// lines splits text at \n, a trailing \r dropped, no empty last line.
func lines(text string) []string {
	text = strings.TrimSuffix(text, "\n")
	if text == "" {
		return nil
	}
	parts := strings.Split(text, "\n")
	for i, part := range parts {
		parts[i] = strings.TrimSuffix(part, "\r")
	}
	return parts
}

// view is the policy as the API shows it: the origins only in the listed mode.
func view(policy config.FramePolicy) PolicyView {
	origins := []string{}
	if policy.Mode == ModeListed {
		origins = append(origins, policy.Origins...)
	}
	return PolicyView{Mode: policy.Mode, Origins: origins}
}

func allows(policy config.FramePolicy, origin string) bool {
	switch policy.Mode {
	case ModeAny:
		return true
	case ModeListed:
		return slices.Contains(policy.Origins, origin)
	}
	return false
}

// framedOrigin is the origin of a page URL as frame-src writes it, when the policy lets the app frame it. Never
// Orbit's own origin: a sandbox with scripts and the same origin is no sandbox.
func framedOrigin(policy config.FramePolicy, url, publicOrigin string) (string, bool) {
	serialized, _, ok := parseHTTPS(url)
	if !ok {
		return "", false
	}
	// The origin: scheme, host and a port that is not the default; the serialization
	// already has them in that form, before the path.
	rest := strings.TrimPrefix(serialized, "https://")
	origin, ok := config.FrameOrigin("https://" + rest[:strings.IndexByte(rest, '/')])
	if !ok || !allows(policy, origin) {
		return "", false
	}
	if own, ok := config.FrameOrigin(publicOrigin); ok && own == origin {
		return "", false
	}
	return origin, true
}

// FrameSources is the origins of the pages the session's user sees and the policy frames, each once; none
// without a session. It is the web app's webapp.Assets.FrameSources.
func (s *Store) FrameSources(auth *session.Authenticator) func(r *http.Request) ([]string, error) {
	return func(r *http.Request) ([]string, error) {
		signedIn := auth.Request(r)
		if signedIn == nil {
			return nil, nil
		}
		policy, err := s.Policy(r.Context())
		if err != nil {
			return nil, err
		}
		if policy.Mode == ModeOff {
			return nil, nil
		}
		urls, err := s.VisibleURLs(r.Context(), signedIn.User.ID)
		if err != nil {
			return nil, err
		}
		var origins []string
		for _, url := range urls {
			if origin, ok := framedOrigin(policy, url, s.publicOrigin); ok && !slices.Contains(origins, origin) {
				origins = append(origins, origin)
			}
		}
		return origins, nil
	}
}
