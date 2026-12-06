package httpx

import (
	"fmt"
	"maps"
	"net/http"
	pathpkg "path"
	"slices"
	"strings"
)

// Router maps "METHOD /path/{param}" patterns to handlers. A path
// that exists with another method answers 405 method_not_allowed; a path that does not exist goes to the
// fallback (the web app). GET routes also answer HEAD, without a body.
type Router struct {
	mux      *http.ServeMux
	paths    map[string]*pathRoutes
	routes   []Route
	fallback http.Handler
	// Paths whose mux pattern conflicts with another one; served with the precedence of zz_d4.go.
	overlaps []string
}

// Route is one registered method and path, as the OpenAPI document names it.
type Route struct {
	Method string // GET, POST, PUT, PATCH, DELETE
	Path   string // /api/v1/workspaces/{workspace_id}/teamspaces
	// Undocumented routes are not in openapi.json (health checks, sockets, OAuth and MCP endpoints, the web app).
	Undocumented bool
}

// pathRoutes are the methods of one path and its Allow header, in registration order.
type pathRoutes struct {
	methods map[string]http.Handler
	allow   string
}

func NewRouter() *Router {
	r := &Router{mux: http.NewServeMux(), paths: map[string]*pathRoutes{}}
	r.mux.Handle("/", http.HandlerFunc(func(w http.ResponseWriter, req *http.Request) {
		r.serveFallback(w, req)
	}))
	return r
}

// Handle registers a route that the OpenAPI document lists. pattern is "METHOD /path".
func (r *Router) Handle(pattern string, h Handler) { r.add(pattern, Adapt(h), false) }

// HandleUndocumented registers a route that the OpenAPI document does not list.
func (r *Router) HandleUndocumented(pattern string, h Handler) { r.add(pattern, Adapt(h), true) }

// HandleHTTP registers a documented route served by a plain http.Handler (streaming, websockets).
func (r *Router) HandleHTTP(pattern string, h http.Handler, undocumented bool) {
	r.add(pattern, h, undocumented)
}

// Fallback serves every path that no route has (the web app's static assets).
func (r *Router) Fallback(h http.Handler) { r.fallback = h }

// Routes are the registered routes in registration order.
func (r *Router) Routes() []Route { return slices.Clone(r.routes) }

func (r *Router) ServeHTTP(w http.ResponseWriter, req *http.Request) {
	path, matched, ok := r.route(req)
	switch {
	case !ok:
		r.mux.ServeHTTP(w, req)
	case path == "":
		r.serveFallback(w, req)
	default:
		r.paths[path].dispatch(w, matched)
	}
}

func (r *Router) serveFallback(w http.ResponseWriter, req *http.Request) {
	if r.fallback == nil {
		http.NotFound(w, req)
		return
	}
	r.fallback.ServeHTTP(w, req)
}

// route finds the path that serves req outside the mux: a path the mux would clean and redirect (the router matches
// "//", "/./" and "/../" as they are, and never redirects), or an overlapping path (zz_d4.go). ok false: the mux
// serves req. path "": no route, the fallback serves req.
func (r *Router) route(req *http.Request) (path string, matched *http.Request, ok bool) {
	if req.Method != http.MethodConnect && cleanPath(req.URL.Path) != req.URL.Path {
		path, matched = r.match(req, slices.Collect(maps.Keys(r.paths)))
		return path, matched, true
	}
	return r.overlap(req)
}

// cleanPath is net/http's cleanPath: the path the mux redirects to when it differs from the request's.
func cleanPath(p string) string {
	if p == "" {
		return "/"
	}
	if p[0] != '/' {
		p = "/" + p
	}
	cleaned := pathpkg.Clean(p)
	if p[len(p)-1] == '/' && cleaned != "/" {
		if len(p) == len(cleaned)+1 && strings.HasPrefix(p, cleaned) {
			return p
		}
		cleaned += "/"
	}
	return cleaned
}

func (r *Router) add(pattern string, h http.Handler, undocumented bool) {
	method, path, ok := strings.Cut(pattern, " ")
	if !ok || !strings.HasPrefix(path, "/") || method != strings.ToUpper(method) {
		panic(fmt.Sprintf("httpx: route pattern %q must be \"METHOD /path\"", pattern))
	}
	routes, known := r.paths[path]
	if !known {
		routes = &pathRoutes{methods: map[string]http.Handler{}}
		r.paths[path] = routes
		muxPattern := path
		if path == "/" {
			muxPattern = "/{$}" // only the root; "/" alone is the fallback for every path
		}
		r.handleMux(path, muxPattern, http.HandlerFunc(func(w http.ResponseWriter, req *http.Request) {
			routes.dispatch(w, req)
		}))
	}
	if _, taken := routes.methods[method]; taken {
		panic(fmt.Sprintf("httpx: route %s registered twice", pattern))
	}
	routes.methods[method] = h
	allow := method
	if method == http.MethodGet {
		allow = "GET,HEAD"
	}
	if routes.allow != "" {
		allow = routes.allow + "," + allow
	}
	routes.allow = allow
	r.routes = append(r.routes, Route{Method: method, Path: path, Undocumented: undocumented})
}

func (p *pathRoutes) dispatch(w http.ResponseWriter, req *http.Request) {
	h, ok := p.methods[req.Method]
	if !ok && req.Method == http.MethodHead {
		h, ok = p.methods[http.MethodGet]
	}
	if !ok {
		methodNotAllowed(w, req)
		return
	}
	h.ServeHTTP(w, req)
}

// WithAllow sets the Allow header on every response to a method that the request's path does not have, also
// on the platform middleware's refusals (403, 429, …).
// Wrap it around the platform middleware.
func (r *Router) WithAllow(next http.Handler) http.Handler {
	return http.HandlerFunc(func(w http.ResponseWriter, req *http.Request) {
		var pattern string
		if path, _, ok := r.route(req); ok {
			pattern = path
		} else {
			_, pattern = r.mux.Handler(req)
		}
		if pattern != "" && pattern != "/" {
			path := pattern
			if path == "/{$}" {
				path = "/"
			}
			if routes := r.paths[path]; routes != nil && !routes.has(req.Method) {
				w.Header().Set("Allow", routes.allow)
			}
		}
		next.ServeHTTP(w, req)
	})
}

func (p *pathRoutes) has(method string) bool {
	_, ok := p.methods[method]
	if !ok && method == http.MethodHead {
		_, ok = p.methods[http.MethodGet]
	}
	return ok
}

// methodNotAllowed writes the 405 method_not_allowed problem.
func methodNotAllowed(w http.ResponseWriter, req *http.Request) {
	WriteProblem(w, NewProblem(http.StatusMethodNotAllowed, "method_not_allowed", "Method not allowed",
		"The requested method is not supported by this route.", req.URL.Path, InfoOf(req).RequestID))
}
