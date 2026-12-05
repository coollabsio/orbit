package orbitimport

// HTTP client for the public API of another Orbit instance (/api/public/v1), used with an
// export API token. The token goes only to the origin the member typed: the URL must be https (or http to a
// loopback address under the development flag), without credentials, and not a local address (an IP literal is
// checked here, a host name when it is dialed, see files.PublicDialer); redirects are not followed.

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net"
	"net/http"
	"net/netip"
	"net/url"
	"os"
	"strconv"
	"strings"
	"sync/atomic"
	"time"
	"unicode/utf8"

	"golang.org/x/net/idna"

	"github.com/coollabsio/orbit/server/internal/platform/files"
	"github.com/coollabsio/orbit/server/internal/taskimport"
	"github.com/coollabsio/orbit/server/internal/workspaceexport"
)

const (
	maxURLBytes   = 2_048
	maxTokenChars = 1_024
	// maxAnswerBytes is the largest JSON answer read into memory.
	maxAnswerBytes = 1024 * 1024
	// downloadIdle is the longest wait for the next chunk of the archive before the download fails.
	downloadIdle = 120 * time.Second
)

type clientErrorKind int

const (
	clientURLInvalid clientErrorKind = iota
	clientTokenInvalid
	// clientScopeMissing: the token exists but is not an export token (insufficient_scope).
	clientScopeMissing
	// clientForbidden: the token's creator may no longer run this export (workspace_action_forbidden).
	clientForbidden
	clientNotFound
	clientNotReady
	clientTooLarge
	// clientUnreachable: connection, timeout or a 5xx: try again later.
	clientUnreachable
	clientAPI
	clientDecode
)

// ClientError is why a request to the other instance failed; Error is its message.
type ClientError struct {
	kind    clientErrorKind
	message string
}

func (e *ClientError) Error() string { return e.message }

func clientError(kind clientErrorKind) *ClientError {
	text := map[clientErrorKind]string{
		clientURLInvalid:   "the instance URL is invalid",
		clientTokenInvalid: "the API token is invalid",
		clientScopeMissing: "the API token has no export scope",
		clientForbidden:    "the token's creator may not run this export",
		clientNotFound:     "the export was not found on the other instance",
		clientNotReady:     "the export is not ready",
	}[kind]
	return &ClientError{kind: kind, message: text}
}

func unreachable(detail string) *ClientError {
	return &ClientError{kind: clientUnreachable, message: "the other Orbit instance could not be reached: " + detail}
}

func decodeError(detail string) *ClientError {
	return &ClientError{kind: clientDecode, message: "the answer of the other Orbit instance could not be read: " + detail}
}

func tooLargeError(limit uint64) *ClientError {
	return &ClientError{kind: clientTooLarge, message: fmt.Sprintf("the archive is larger than %d bytes", limit)}
}

func isClientError(err error, kind clientErrorKind) bool {
	var clientErr *ClientError
	return errors.As(err, &clientErr) && clientErr.kind == kind
}

// RemoteMe is GET /api/public/v1/me, the parts the importer uses.
type RemoteMe struct {
	Workspace      RemoteNamed
	Workspaces     []RemoteGrant
	User           *RemoteUser
	ServiceAccount *RemoteNamed
}

type RemoteNamed struct {
	ID   string `json:"id"`
	Name string `json:"name"`
}

type RemoteGrant struct {
	Scopes []string `json:"scopes"`
}

type RemoteUser struct {
	Email       string `json:"email"`
	DisplayName string `json:"display_name"`
}

func (m *RemoteMe) UnmarshalJSON(data []byte) error {
	var raw struct {
		Workspace      *RemoteNamed     `json:"workspace"`
		Workspaces     *[]RemoteGrant   `json:"workspaces"`
		User           *json.RawMessage `json:"user"`
		ServiceAccount *json.RawMessage `json:"service_account"`
	}
	if err := json.Unmarshal(data, &raw); err != nil {
		return err
	}
	fields, ok := fieldsOf(data)
	if !ok || raw.Workspace == nil || !hasStrings(fields["workspace"], "id", "name") {
		return errors.New("missing field `workspace`")
	}
	*m = RemoteMe{Workspace: *raw.Workspace}
	if raw.Workspaces != nil {
		m.Workspaces = *raw.Workspaces
	}
	if raw.User != nil && !isNull(*raw.User) {
		if !hasStrings(*raw.User, "email", "display_name") {
			return errors.New("invalid field `user`")
		}
		m.User = &RemoteUser{}
		if err := json.Unmarshal(*raw.User, m.User); err != nil {
			return err
		}
	}
	if raw.ServiceAccount != nil && !isNull(*raw.ServiceAccount) {
		if !hasStrings(*raw.ServiceAccount, "id", "name") {
			return errors.New("invalid field `service_account`")
		}
		m.ServiceAccount = &RemoteNamed{}
		if err := json.Unmarshal(*raw.ServiceAccount, m.ServiceAccount); err != nil {
			return err
		}
	}
	return nil
}

// hasStrings: raw is an object whose fields names are all strings (required string fields).
func hasStrings(raw json.RawMessage, names ...string) bool {
	fields, ok := fieldsOf(raw)
	if !ok {
		return false
	}
	for _, name := range names {
		if _, ok := stringField(fields, name, true); !ok {
			return false
		}
	}
	return true
}

// ExportMode is the export mode the token's scope allows; false for any other token.
func (m *RemoteMe) ExportMode() (workspaceexport.ExportMode, bool) {
	var scopes []string
	for _, grant := range m.Workspaces {
		scopes = append(scopes, grant.Scopes...)
	}
	if len(scopes) == 1 {
		switch scopes[0] {
		case "workspace:export":
			return workspaceexport.ModeFull, true
		case "workspace:export:personal":
			return workspaceexport.ModePersonal, true
		}
	}
	return "", false
}

// RemoteExport is POST /exports and GET /exports/{id}, the parts the importer uses.
type RemoteExport struct {
	ID     string                                `json:"id"`
	Status workspaceexport.WorkspaceExportStatus `json:"status"`
	Mode   workspaceexport.ExportMode            `json:"mode"`
}

func (e *RemoteExport) UnmarshalJSON(data []byte) error {
	var raw struct {
		ID     *string `json:"id"`
		Status *string `json:"status"`
		Mode   *string `json:"mode"`
	}
	if err := json.Unmarshal(data, &raw); err != nil {
		return err
	}
	if raw.ID == nil || raw.Status == nil || raw.Mode == nil {
		return errors.New("missing field")
	}
	status := workspaceexport.WorkspaceExportStatus(*raw.Status)
	switch status {
	case workspaceexport.StatusQueued, workspaceexport.StatusRunning, workspaceexport.StatusReady,
		workspaceexport.StatusFailed:
	default:
		return fmt.Errorf("unknown variant `%s`", *raw.Status)
	}
	mode := workspaceexport.ExportMode(*raw.Mode)
	if !validMode(mode) {
		return fmt.Errorf("unknown variant `%s`", *raw.Mode)
	}
	*e = RemoteExport{ID: *raw.ID, Status: status, Mode: mode}
	return nil
}

func validMode(mode workspaceexport.ExportMode) bool {
	return mode == workspaceexport.ModeFull || mode == workspaceexport.ModePersonal
}

// ParseOrigin is parse_origin: the origin of another Orbit instance, checked as OrbitClient requires. The path,
// query and fragment of what the member typed are dropped. The result ends with "/".
func ParseOrigin(raw string, allowLocal bool) (string, error) {
	raw = taskimport.TrimSpace(raw)
	if raw == "" || len(raw) > maxURLBytes {
		return "", clientError(clientURLInvalid)
	}
	parsed, err := url.Parse(raw)
	if err != nil || parsed.Opaque != "" || parsed.User != nil {
		return "", clientError(clientURLInvalid)
	}
	scheme := strings.ToLower(parsed.Scheme)
	host := parsed.Hostname()
	port := parsed.Port()
	if host == "" || strings.ContainsAny(host, " \t\r\n%/\\?#@<>^|") {
		return "", clientError(clientURLInvalid)
	}
	if port != "" {
		number, err := strconv.ParseUint(port, 10, 16)
		if err != nil {
			return "", clientError(clientURLInvalid)
		}
		port = strconv.FormatUint(number, 10)
	}
	var loopback, public bool
	if ip, err := netip.ParseAddr(host); err == nil && ip.Zone() == "" {
		loopback, public = ip.IsLoopback(), files.IsPublicIP(ip)
		if ip.Is6() {
			host = "[" + ip.String() + "]"
		} else {
			host = ip.String()
		}
	} else if strings.Contains(host, ":") {
		return "", clientError(clientURLInvalid)
	} else {
		ascii, err := idna.Lookup.ToASCII(strings.ToLower(host))
		if err != nil || ascii == "" {
			return "", clientError(clientURLInvalid)
		}
		host = ascii
		loopback = strings.EqualFold(host, "localhost")
		public = !loopback
	}
	var allowed bool
	switch scheme {
	case "https":
		allowed = public || (allowLocal && loopback)
	case "http":
		allowed = allowLocal && loopback
	}
	if !allowed {
		return "", clientError(clientURLInvalid)
	}
	if port != "" && !(scheme == "https" && port == "443") && !(scheme == "http" && port == "80") {
		host += ":" + port
	}
	return scheme + "://" + host + "/", nil
}

// OrbitClient is a client for one origin and one token.
type OrbitClient struct {
	http          *http.Client
	origin        string
	authorization string
	userAgent     string
}

// NewOrbitClient checks the token's characters; origin comes from ParseOrigin.
func NewOrbitClient(origin, token string, allowLocal bool, version string) (*OrbitClient, error) {
	token = taskimport.TrimSpace(token)
	if token == "" || utf8.RuneCountInString(token) > maxTokenChars || !asciiGraphic(token) {
		return nil, clientError(clientTokenInvalid)
	}
	dialer := &net.Dialer{Timeout: 10 * time.Second}
	dial := dialer.DialContext
	if !allowLocal {
		dial = files.PublicDialer(dialer)
	}
	transport := &http.Transport{
		// A proxy from the environment would resolve the host itself, past the checks here.
		Proxy:                 nil,
		DialContext:           dial,
		ForceAttemptHTTP2:     true,
		TLSHandshakeTimeout:   10 * time.Second,
		MaxIdleConnsPerHost:   2,
		IdleConnTimeout:       90 * time.Second,
		ResponseHeaderTimeout: 0,
	}
	client := &http.Client{
		Transport: transport,
		CheckRedirect: func(*http.Request, []*http.Request) error {
			return http.ErrUseLastResponse
		},
	}
	return &OrbitClient{http: client, origin: origin, authorization: "Bearer " + token,
		userAgent: "Orbit/" + version + " (import)"}, nil
}

func asciiGraphic(value string) bool {
	for i := 0; i < len(value); i++ {
		if value[i] < 0x21 || value[i] > 0x7e {
			return false
		}
	}
	return true
}

func (c *OrbitClient) endpoint(path string) string {
	return strings.TrimSuffix(c.origin, "/") + "/api/public/v1/" + path
}

func (c *OrbitClient) send(ctx context.Context, method, path string, body []byte, accept string,
	timeout time.Duration) (*http.Response, context.CancelFunc, error) {
	cancel := context.CancelFunc(func() {})
	if timeout > 0 {
		ctx, cancel = context.WithTimeout(ctx, timeout)
	}
	var reader io.Reader
	if body != nil {
		reader = bytes.NewReader(body)
	}
	request, err := http.NewRequestWithContext(ctx, method, c.endpoint(path), reader)
	if err != nil {
		cancel()
		return nil, nil, unreachable(err.Error())
	}
	request.Header.Set("Accept", accept)
	request.Header.Set("Authorization", c.authorization)
	request.Header.Set("User-Agent", c.userAgent)
	if body != nil {
		request.Header.Set("Content-Type", "application/json")
	}
	response, err := c.http.Do(request)
	if err != nil {
		cancel()
		return nil, nil, unreachable(transportText(err))
	}
	return response, cancel, nil
}

// transportText is the error without the request URL (reqwest names the URL; the token is never in it).
func transportText(err error) string {
	var urlErr *url.Error
	if errors.As(err, &urlErr) {
		return urlErr.Err.Error()
	}
	return err.Error()
}

// Me validates the token and names its workspace and creator.
func (c *OrbitClient) Me(ctx context.Context) (RemoteMe, error) {
	var me RemoteMe
	err := c.json(ctx, http.MethodGet, "me", nil, 20*time.Second, &me)
	return me, err
}

// StartExport starts an export of mode, or returns the one already running.
func (c *OrbitClient) StartExport(ctx context.Context, mode workspaceexport.ExportMode) (RemoteExport, error) {
	body, _ := json.Marshal(map[string]string{"mode": string(mode)})
	var export RemoteExport
	err := c.json(ctx, http.MethodPost, "exports", body, 30*time.Second, &export)
	return export, err
}

func (c *OrbitClient) Export(ctx context.Context, exportID string) (RemoteExport, error) {
	var export RemoteExport
	err := c.json(ctx, http.MethodGet, "exports/"+exportID, nil, 30*time.Second, &export)
	return export, err
}

// DownloadExport streams the ready export's ZIP to path and returns its size. More than maxBytes (also announced
// by Content-Length) fails before the file is complete, and so does a wait of more than downloadIdle for the next
// chunk. Cancel ctx to stop it.
func (c *OrbitClient) DownloadExport(ctx context.Context, exportID, path string, maxBytes uint64) (uint64, error) {
	ctx, cancel := context.WithCancel(ctx)
	defer cancel()
	response, done, err := c.send(ctx, http.MethodGet, "exports/"+exportID+"/download", nil, "application/zip", 0)
	if err != nil {
		return 0, err
	}
	defer done()
	defer response.Body.Close()
	if response.StatusCode < 200 || response.StatusCode > 299 {
		return 0, c.problem(response)
	}
	if response.ContentLength >= 0 && uint64(response.ContentLength) > maxBytes {
		return 0, tooLargeError(maxBytes)
	}
	file, err := os.Create(path)
	if err != nil {
		return 0, unreachable(err.Error())
	}
	defer file.Close()
	var stalled atomic.Bool
	idle := time.AfterFunc(downloadIdle, func() { stalled.Store(true); cancel() })
	defer idle.Stop()
	var size uint64
	buffer := make([]byte, 64*1024)
	for {
		n, readErr := response.Body.Read(buffer)
		idle.Reset(downloadIdle)
		if n > 0 {
			size += uint64(n)
			if size > maxBytes {
				return 0, tooLargeError(maxBytes)
			}
			if _, err := file.Write(buffer[:n]); err != nil {
				return 0, unreachable(err.Error())
			}
		}
		if readErr == io.EOF {
			break
		}
		if readErr != nil {
			if stalled.Load() {
				return 0, unreachable("the download stalled")
			}
			return 0, unreachable(transportText(readErr))
		}
	}
	if err := file.Sync(); err != nil {
		return 0, unreachable(err.Error())
	}
	return size, nil
}

func (c *OrbitClient) json(ctx context.Context, method, path string, body []byte, timeout time.Duration,
	dst any) error {
	response, done, err := c.send(ctx, method, path, body, "application/json", timeout)
	if err != nil {
		return err
	}
	defer done()
	defer response.Body.Close()
	if response.StatusCode < 200 || response.StatusCode > 299 {
		return c.problem(response)
	}
	data, err := limitedBody(response)
	if err != nil {
		return err
	}
	if err := json.Unmarshal(data, dst); err != nil {
		return decodeError(err.Error())
	}
	return nil
}

func (c *OrbitClient) problem(response *http.Response) error {
	var body struct {
		Code   string `json:"code"`
		Detail string `json:"detail"`
	}
	if data, err := limitedBody(response); err == nil {
		if json.Unmarshal(data, &body) != nil {
			body.Code, body.Detail = "", ""
		}
	}
	status := response.StatusCode
	switch {
	case status == http.StatusUnauthorized:
		return clientError(clientTokenInvalid)
	case status == http.StatusForbidden && body.Code == "insufficient_scope":
		return clientError(clientScopeMissing)
	case status == http.StatusForbidden:
		return clientError(clientForbidden)
	case status == http.StatusNotFound:
		return clientError(clientNotFound)
	case status == http.StatusConflict && body.Code == "export_not_ready":
		return clientError(clientNotReady)
	case status >= 500 || status == http.StatusTooManyRequests:
		return unreachable("HTTP " + statusText(status))
	}
	message := body.Code
	if body.Detail != "" {
		message = firstChars(body.Detail, 300)
	}
	return &ClientError{kind: clientAPI,
		message: fmt.Sprintf("the other Orbit instance answered %d: %s", status, message)}
}

// statusText is http::StatusCode's Display: "503 Service Unavailable".
func statusText(status int) string {
	if text := http.StatusText(status); text != "" {
		return strconv.Itoa(status) + " " + text
	}
	return strconv.Itoa(status)
}

func limitedBody(response *http.Response) ([]byte, error) {
	data, err := io.ReadAll(io.LimitReader(response.Body, maxAnswerBytes+1))
	if err != nil {
		return nil, unreachable(transportText(err))
	}
	if len(data) > maxAnswerBytes {
		return nil, decodeError("the answer is too large")
	}
	return data, nil
}
