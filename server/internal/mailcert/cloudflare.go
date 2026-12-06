package mailcert

// The Cloudflare API calls for automatic DNS-01: check the token on the zone,
// create the TXT record, delete it. The token never goes into an error text: the texts land in last_error and on
// the admin page.

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net/http"
	"net/url"
	"slices"
	"strings"
)

const cloudflareAPI = "https://api.cloudflare.com/client/v4"

// Cloudflare's error codes for a token it does not accept: 9106 for a malformed one (with HTTP 400), 9109 and
// 10000 for an unknown or expired one.
var tokenRefused = []int64{9106, 9109, 10000}

// "Could not route to /zones/…": a zone ID Cloudflare does not know (with HTTP 400).
var zoneUnknown = []int64{7000, 7003}

// Cloudflare is the client of the Cloudflare DNS API.
type Cloudflare struct {
	http      *http.Client
	userAgent string
	base      string
}

func newCloudflare(client *http.Client, userAgent, base string) *Cloudflare {
	return &Cloudflare{http: client, userAgent: userAgent, base: strings.TrimRight(base, "/")}
}

// IsCloudflareID is whether value is a Cloudflare zone or record ID: 32 lower-case hex digits. They go into the
// request path.
func IsCloudflareID(value string) bool {
	if len(value) != 32 {
		return false
	}
	for i := 0; i < len(value); i++ {
		if b := value[i]; !(b >= '0' && b <= '9' || b >= 'a' && b <= 'f') {
			return false
		}
	}
	return true
}

func (c *Cloudflare) do(ctx context.Context, method, path, token string, query string, body any) (*http.Response, error) {
	var reader io.Reader
	if body != nil {
		encoded, err := json.Marshal(body)
		if err != nil {
			return nil, err
		}
		reader = bytes.NewReader(encoded)
	}
	target := c.base + path
	if query != "" {
		target += "?" + query
	}
	request, err := http.NewRequestWithContext(ctx, method, target, reader)
	if err != nil {
		return nil, err
	}
	request.Header.Set("Authorization", "Bearer "+token)
	request.Header.Set("User-Agent", c.userAgent)
	if body != nil {
		request.Header.Set("Content-Type", "application/json")
	}
	return c.http.Do(request)
}

// Check lists the TXT records at name: proves that the token can read the zone's DNS records. The error is the
// text for the admin.
func (c *Cloudflare) Check(ctx context.Context, token, zoneID, name string) error {
	query := "type=TXT&name=" + url.QueryEscape(name)
	response, err := c.do(ctx, http.MethodGet, "/zones/"+zoneID+"/dns_records", token, query, nil)
	_, err = read(response, err, func(raw json.RawMessage) error {
		var records []json.RawMessage
		if err := json.Unmarshal(raw, &records); err != nil {
			return err
		}
		for _, record := range records {
			if _, err := recordID(record); err != nil {
				return err
			}
		}
		return nil
	})
	return err
}

// CreateTxt creates the TXT record and answers its ID.
func (c *Cloudflare) CreateTxt(ctx context.Context, token, zoneID, name, value string) (string, error) {
	// The JSON keys are sorted, as a Go map does.
	body := map[string]any{"type": "TXT", "name": name, "content": value, "ttl": 60}
	response, err := c.do(ctx, http.MethodPost, "/zones/"+zoneID+"/dns_records", token, "", body)
	var id string
	found, err := read(response, err, func(raw json.RawMessage) error {
		var parseErr error
		id, parseErr = recordID(raw)
		return parseErr
	})
	if err != nil {
		return "", err
	}
	if !found {
		return "", errors.New("Cloudflare did not answer the new record.")
	}
	if !IsCloudflareID(id) {
		return "", errors.New("Cloudflare answered a record ID that is not valid.")
	}
	return id, nil
}

// Delete deletes the TXT record; one that is gone already counts as deleted.
func (c *Cloudflare) Delete(ctx context.Context, token, zoneID, recordID string) error {
	response, err := c.do(ctx, http.MethodDelete, "/zones/"+zoneID+"/dns_records/"+recordID, token, "", nil)
	if err == nil && response.StatusCode == http.StatusNotFound {
		response.Body.Close()
		return nil
	}
	_, err = read(response, err, func(json.RawMessage) error { return nil })
	return err
}

// recordID reads the `id` of a record (Record { id: String }).
func recordID(raw json.RawMessage) (string, error) {
	var record struct {
		ID *string `json:"id"`
	}
	if err := json.Unmarshal(raw, &record); err != nil {
		return "", err
	}
	if record.ID == nil {
		return "", errors.New("missing field `id`")
	}
	return *record.ID, nil
}

type apiMessage struct {
	Code    int64  `json:"code"`
	Message string `json:"message"`
}

// envelope reads {"errors": […], "result": …} : errors defaults to [] when absent, result to
// None when absent or null. result is the raw result, nil for None.
func envelope(body []byte) (errs []apiMessage, result json.RawMessage, err error) {
	var fields map[string]json.RawMessage
	if err := json.Unmarshal(body, &fields); err != nil {
		return nil, nil, err
	}
	if fields == nil {
		return nil, nil, errors.New("not an object")
	}
	if raw, ok := fields["errors"]; ok {
		if err := json.Unmarshal(raw, &errs); err != nil || errs == nil {
			return nil, nil, errors.New("invalid errors")
		}
	}
	if raw, ok := fields["result"]; ok && string(raw) != "null" {
		result = raw
	}
	return errs, result, nil
}

// read gives the result of a successful answer (found false: none), else the text for the
// admin.
func read(response *http.Response, err error, parse func(json.RawMessage) error) (bool, error) {
	if err != nil {
		return false, fmt.Errorf("Cloudflare could not be reached: %s", withoutURL(err))
	}
	defer response.Body.Close()
	body, _ := io.ReadAll(response.Body)
	status := response.StatusCode
	if status >= 200 && status < 300 {
		_, result, err := envelope(body)
		if err == nil && result != nil {
			err = parse(result)
		}
		if err != nil {
			return false, errors.New("Cloudflare sent an answer Orbit cannot read.")
		}
		return result != nil, nil
	}
	var code int64
	message := ""
	if errs, _, err := envelope(body); err == nil && len(errs) > 0 {
		code, message = errs[0].Code, errs[0].Message
	}
	switch {
	case slices.Contains(tokenRefused, code):
		return false, errors.New("Cloudflare refused the token. It needs Zone → DNS → Edit for this zone.")
	case slices.Contains(zoneUnknown, code):
		return false, errors.New("Cloudflare does not know this zone ID.")
	case status == http.StatusUnauthorized || status == http.StatusForbidden:
		return false, errors.New("Cloudflare refused the token. It needs Zone → DNS → Edit for this zone.")
	case status == http.StatusNotFound:
		return false, errors.New("Cloudflare does not know this zone ID.")
	case status == http.StatusTooManyRequests:
		return false, errors.New("Cloudflare limits the requests. Try again in a few minutes.")
	case message != "":
		return false, fmt.Errorf("Cloudflare answered %s: %s", statusText(status), message)
	default:
		return false, fmt.Errorf("Cloudflare answered %s.", statusText(status))
	}
}

// statusText is http::StatusCode's Display: "404 Not Found".
func statusText(status int) string {
	text := http.StatusText(status)
	if text == "" {
		text = "<unknown status code>"
	}
	return fmt.Sprintf("%d %s", status, text)
}

// withoutURL is the transport error without the request URL (reqwest's without_url).
func withoutURL(err error) string {
	var urlErr *url.Error
	if errors.As(err, &urlErr) {
		return urlErr.Err.Error()
	}
	return err.Error()
}
