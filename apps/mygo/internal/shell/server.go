package shell

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net/http"
	"net/url"
	"strings"
	"time"
)

// CloudServer is the server a new install starts with.
const CloudServer = "https://app.orbit.so"

// NormalizeServer turns what a user typed into an origin: `orbit.example.com` becomes `https://orbit.example.com`,
// and an explicit `http://` stays for local servers.
func NormalizeServer(input string) (string, error) {
	in := strings.TrimRight(strings.TrimSpace(input), "/")
	if in == "" {
		return "", errors.New("Enter the address of your Orbit server.")
	}
	if !strings.HasPrefix(strings.ToLower(in), "http://") && !strings.HasPrefix(strings.ToLower(in), "https://") {
		in = "https://" + in
	}
	u, err := url.Parse(in)
	if err != nil || u.Host == "" || u.User != nil || (u.Path != "" && u.Path != "/") || u.RawQuery != "" || u.Fragment != "" {
		return "", fmt.Errorf("%q is not a server address.", input)
	}
	return strings.ToLower(u.Scheme) + "://" + strings.ToLower(u.Host), nil
}

// Probe checks that server answers as an Orbit server (`GET /api/v1/setup/status`).
func Probe(ctx context.Context, client *http.Client, server string) error {
	ctx, cancel := context.WithTimeout(ctx, 10*time.Second)
	defer cancel()
	req, err := http.NewRequestWithContext(ctx, http.MethodGet, server+"/api/v1/setup/status", nil)
	if err != nil {
		return err
	}
	resp, err := client.Do(req)
	if err != nil {
		return fmt.Errorf("%s could not be reached.", server)
	}
	defer resp.Body.Close()
	var status struct {
		Complete *bool `json:"complete"`
	}
	if resp.StatusCode != http.StatusOK || json.NewDecoder(io.LimitReader(resp.Body, 64<<10)).Decode(&status) != nil || status.Complete == nil {
		return fmt.Errorf("%s is not an Orbit server.", server)
	}
	return nil
}

// Problem is an error answer of the server (RFC 9457 problem details).
type Problem struct {
	Status int    `json:"status"`
	Code   string `json:"code"`
	Title  string `json:"title"`
	Detail string `json:"detail"`
}

func (p *Problem) Error() string {
	switch {
	case p.Detail != "":
		return p.Detail
	case p.Title != "":
		return p.Title
	}
	return fmt.Sprintf("The server answered %d.", p.Status)
}

// ProblemCode is the server's code for the error, e.g. "push_not_configured".
func (p *Problem) ProblemCode() string { return p.Code }

// Upstream calls the Orbit server as the signed-in user, for what the shell does itself (push registration).
type Upstream struct {
	Server func() string
	Tokens Tokens
	Client *http.Client
}

// ErrSignedOut is returned by Upstream calls made without a session.
var ErrSignedOut = errors.New("Sign in to Orbit first.")

// PostJSON posts body to the server and returns a *Problem for an error answer.
func (u Upstream) PostJSON(ctx context.Context, path string, body any) error {
	token := u.Tokens.Token()
	if token == "" {
		return ErrSignedOut
	}
	data, err := json.Marshal(body)
	if err != nil {
		return err
	}
	ctx, cancel := context.WithTimeout(ctx, 15*time.Second)
	defer cancel()
	req, err := http.NewRequestWithContext(ctx, http.MethodPost, u.Server()+path, bytes.NewReader(data))
	if err != nil {
		return err
	}
	req.Header.Set("Content-Type", "application/json")
	req.Header.Set("Accept", "application/json")
	req.Header.Set("Authorization", "Bearer "+token)
	client := u.Client
	if client == nil {
		client = http.DefaultClient
	}
	resp, err := client.Do(req)
	if err != nil {
		return errors.New("The Orbit server could not be reached.")
	}
	defer resp.Body.Close()
	if resp.StatusCode >= 400 {
		p := &Problem{}
		_ = json.NewDecoder(io.LimitReader(resp.Body, 64<<10)).Decode(p)
		p.Status = resp.StatusCode
		return p
	}
	return nil
}
