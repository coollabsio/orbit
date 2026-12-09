// Package httpx is Orbit's HTTP core: the handler signature, problem+json errors, request decoding, the router
// and the platform middleware.
package httpx

import (
	"net/http"

	"github.com/coollabsio/orbit/server/internal/platform/jsonx"
)

// Problem is the problem+json body of every error (RFC 9457 with Orbit's extensions). The optional fields are
// left out when empty, and the fields keep the order that earlier Orbit servers wrote.
type Problem struct {
	Type      string              `json:"type"`
	Title     string              `json:"title"`
	Status    int                 `json:"status"`
	Code      string              `json:"code"`
	Detail    string              `json:"detail"`
	Instance  string              `json:"instance"`
	RequestID string              `json:"request_id"`
	Errors    map[string][]string `json:"errors,omitempty"`
	Conflict  *Conflict           `json:"conflict,omitempty"`
	// JSON path of the first invalid filter node (invalid_filter).
	Path *string `json:"path,omitempty"`
	// The message and place of a formula error (formula_invalid).
	Formula any `json:"formula,omitempty"`
	// A machine-readable reason, such as send_not_ready.
	Reason     *string `json:"reason,omitempty"`
	LimitBytes *int64  `json:"limit_bytes,omitempty"`
	SizeBytes  *int64  `json:"size_bytes,omitempty"`
	OutboundID *string `json:"outbound_id,omitempty"`
}

// Conflict is the `conflict` member of a 409.
type Conflict struct {
	CurrentVersion *int64  `json:"current_version,omitempty"`
	Current        any     `json:"current,omitempty"`
	Refresh        *string `json:"refresh,omitempty"`
	Field          *string `json:"field,omitempty"`
}

const problemTypePrefix = "https://docs.orbit.dev/problems/"

// NewProblem is a problem whose type URI is made from its code, as every route error makes it.
func NewProblem(status int, code, title, detail, instance, requestID string) Problem {
	return Problem{Type: problemTypePrefix + code, Title: title, Status: status, Code: code, Detail: detail,
		Instance: instance, RequestID: requestID}
}

// InternalProblem is the generic 500 body; it never carries private error text.
func InternalProblem(instance, requestID string) Problem {
	return Problem{Type: problemTypePrefix + "internal-error", Title: "Internal server error", Status: 500,
		Code: "internal_error", Detail: "An unexpected error occurred. Use the request ID when contacting support.",
		Instance: instance, RequestID: requestID}
}

// WriteProblem writes p as application/problem+json with p.Status.
func WriteProblem(w http.ResponseWriter, p Problem) {
	w.Header().Set("Content-Type", "application/problem+json")
	w.WriteHeader(p.Status)
	body, _ := MarshalJSON(p)
	_, _ = w.Write(body)
}

// MarshalJSON encodes v with jsonx.Marshal, the JSON encoding of every API response.
func MarshalJSON(v any) ([]byte, error) { return jsonx.Marshal(v) }
