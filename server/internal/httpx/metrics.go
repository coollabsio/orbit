package httpx

import (
	"bufio"
	"io"
	"net"
	"net/http"
	"strconv"
	"sync"
	"sync/atomic"
)

// Metrics counts the public HTTP requests.
type Metrics struct {
	requests atomic.Uint64
	inFlight atomic.Int64
}

// Instrument counts the requests of next. A request stops counting as in flight when its handler returns or when
// it hijacks the connection (a WebSocket upgrade).
func (m *Metrics) Instrument(next http.Handler) http.Handler {
	return http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		m.requests.Add(1)
		m.inFlight.Add(1)
		tracked := &metricsWriter{ResponseWriter: w, metrics: m}
		defer tracked.done()
		next.ServeHTTP(tracked, r)
	})
}

// Handler serves GET /metrics in the Prometheus text format; other paths are 404 and other methods 405, both
// without a body.
func (m *Metrics) Handler() http.Handler {
	return http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.URL.Path != "/metrics" {
			w.WriteHeader(http.StatusNotFound)
			return
		}
		if r.Method != http.MethodGet && r.Method != http.MethodHead {
			w.Header().Set("Allow", "GET,HEAD")
			w.WriteHeader(http.StatusMethodNotAllowed)
			return
		}
		w.Header().Set("Content-Type", "text/plain; version=0.0.4; charset=utf-8")
		_, _ = w.Write([]byte("# HELP orbit_http_requests_total Public HTTP requests handled.\n" +
			"# TYPE orbit_http_requests_total counter\n" +
			"orbit_http_requests_total " + strconv.FormatUint(m.requests.Load(), 10) + "\n" +
			"# HELP orbit_http_requests_in_flight Public HTTP requests currently running.\n" +
			"# TYPE orbit_http_requests_in_flight gauge\n" +
			"orbit_http_requests_in_flight " + strconv.FormatInt(m.inFlight.Load(), 10) + "\n"))
	})
}

type metricsWriter struct {
	http.ResponseWriter
	metrics *Metrics
	once    sync.Once
}

func (w *metricsWriter) done() { w.once.Do(func() { w.metrics.inFlight.Add(-1) }) }

func (w *metricsWriter) ReadFrom(src io.Reader) (int64, error) {
	if readerFrom, ok := w.ResponseWriter.(io.ReaderFrom); ok {
		return readerFrom.ReadFrom(src)
	}
	return io.Copy(struct{ io.Writer }{w.ResponseWriter}, src)
}

func (w *metricsWriter) Hijack() (net.Conn, *bufio.ReadWriter, error) {
	conn, rw, err := http.NewResponseController(w.ResponseWriter).Hijack()
	if err == nil {
		w.done()
	}
	return conn, rw, err
}

func (w *metricsWriter) FlushError() error {
	return http.NewResponseController(w.ResponseWriter).Flush()
}

func (w *metricsWriter) Flush() { _ = w.FlushError() }

func (w *metricsWriter) Unwrap() http.ResponseWriter { return w.ResponseWriter }
