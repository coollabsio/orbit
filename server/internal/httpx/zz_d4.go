package httpx

import (
	"net/http"
	"net/url"
	"strings"
)

// zz_d4.go (D4, pages): route precedence for paths that net/http's ServeMux refuses as conflicting.
// A static segment wins over a parameter at the first place two routes differ, so
// GET /pages/trash/{page_id} and GET /pages/{page_id}/versions can both exist: /pages/trash/versions is the first.
// ServeMux panics on such a pair, because neither pattern is more specific than the other. The router registers
// the later path of such a pair outside the mux and picks between the two by this rule for each request.

// handleMux registers a mux pattern; a pattern that conflicts with an earlier one is kept as an overlap.
func (r *Router) handleMux(path, muxPattern string, h http.Handler) {
	defer func() {
		if recovered := recover(); recovered != nil {
			message, _ := recovered.(string)
			if err, ok := recovered.(error); ok {
				message = err.Error()
			}
			if !strings.Contains(message, "conflicts with pattern") {
				panic(recovered)
			}
			r.overlaps = append(r.overlaps, path)
		}
	}()
	r.mux.Handle(muxPattern, h)
}

// overlap is the overlapping path that serves req, with req carrying its path values, when matchit's rule prefers
// it to the mux's own match.
func (r *Router) overlap(req *http.Request) (string, *http.Request, bool) {
	if len(r.overlaps) == 0 {
		return "", nil, false
	}
	best, matched := r.match(req, r.overlaps)
	if best == "" {
		return "", nil, false
	}
	if _, pattern := r.mux.Handler(req); pattern != "" && pattern != "/" && preferred(pattern, best) {
		return "", nil, false
	}
	return best, matched, true
}

// match is the path of paths that matchit prefers for req, and req carrying its path values; "" when none matches.
func (r *Router) match(req *http.Request, paths []string) (string, *http.Request) {
	segments := strings.Split(req.URL.EscapedPath(), "/")
	best := ""
	var values map[string]string
	for _, path := range paths {
		found, ok := matchSegments(strings.Split(path, "/"), segments)
		if ok && (best == "" || preferred(path, best)) {
			best, values = path, found
		}
	}
	if best == "" {
		return "", nil
	}
	matched := req.Clone(req.Context())
	for name, value := range values {
		matched.SetPathValue(name, value)
	}
	return best, matched
}

// matchSegments matches a pattern's segments against a path's escaped segments as matchit does, and returns the
// unescaped values of the parameters. {name} matches any segment ("", "." and ".." too), except an empty last one.
func matchSegments(pattern, path []string) (map[string]string, bool) {
	if len(pattern) != len(path) {
		return nil, false
	}
	values := map[string]string{}
	for i, part := range pattern {
		segment, err := url.PathUnescape(path[i])
		if err != nil {
			return nil, false
		}
		if strings.HasPrefix(part, "{") && strings.HasSuffix(part, "}") {
			if segment == "" && i == len(pattern)-1 {
				return nil, false
			}
			values[strings.TrimSuffix(strings.TrimPrefix(part, "{"), "}")] = segment
			continue
		}
		if part != segment {
			return nil, false
		}
	}
	return values, true
}

// preferred: whether matchit prefers pattern a to b, both matching one request: at the first segment where one is
// static and the other a parameter, the static one.
func preferred(a, b string) bool {
	as, bs := strings.Split(a, "/"), strings.Split(b, "/")
	for i := 0; i < len(as) && i < len(bs); i++ {
		aParam, bParam := strings.HasPrefix(as[i], "{"), strings.HasPrefix(bs[i], "{")
		if aParam != bParam {
			return !aParam
		}
	}
	return false
}

// UpgradeHeader is the header of a WebSocket 101 (D4, collab; chat can use it too). gorilla writes the 101 on the
// hijacked connection itself, so the platform writer never adds its headers: the socket passes these to Upgrade,
// and the 101 carries x-request-id and the security headers.
func UpgradeHeader(w http.ResponseWriter) http.Header {
	for {
		if pw, ok := w.(*platformWriter); ok {
			pw.mu.Lock()
			header := pw.header.Clone()
			pw.mu.Unlock()
			if header == nil {
				header = http.Header{}
			}
			header.Set("X-Request-Id", pw.info.RequestID)
			addSecurityHeaders(header, pw.info.Secure, pw.p.csp, pw.info.FrameSources)
			return header
		}
		unwrapper, ok := w.(interface{ Unwrap() http.ResponseWriter })
		if !ok {
			return w.Header().Clone()
		}
		w = unwrapper.Unwrap()
	}
}
