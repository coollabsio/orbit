package mailsend

import (
	"bytes"
	"crypto/sha256"
	"encoding/base64"
	"encoding/hex"
	"encoding/json"
	"fmt"
	"io"
	"mime"
	mimemultipart "mime/multipart"
	"net"
	"net/http"
	"net/http/httptest"
	"reflect"
	"slices"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/coollabsio/orbit/server/internal/maildns"
	"github.com/coollabsio/orbit/server/internal/mailstore"
	"github.com/coollabsio/orbit/server/internal/platform/files"
)

// captured is one request the fake API got.
type captured struct {
	method  string
	path    string
	host    string
	headers http.Header
	body    []byte
}

type fakeAPI struct {
	mu       sync.Mutex
	requests []captured
}

func (f *fakeAPI) all() []captured {
	f.mu.Lock()
	defer f.mu.Unlock()
	return slices.Clone(f.requests)
}

// startAPI is a fake provider API that records every request and answers status with body(request).
func startAPI(t *testing.T, status int, body func(*captured) string) (string, *fakeAPI) {
	t.Helper()
	api := &fakeAPI{}
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		data, _ := io.ReadAll(r.Body)
		request := captured{method: r.Method, path: r.URL.Path, host: r.Host, headers: r.Header.Clone(), body: data}
		reply := body(&request)
		api.mu.Lock()
		api.requests = append(api.requests, request)
		api.mu.Unlock()
		w.WriteHeader(status)
		_, _ = io.WriteString(w, reply)
	}))
	t.Cleanup(server.Close)
	return server.URL, api
}

func jsonText(t *testing.T, value any) string {
	t.Helper()
	text, err := json.Marshal(value)
	if err != nil {
		t.Fatal(err)
	}
	return string(text)
}

func mailgunRoute(base string) *mailstore.SendRoute {
	return testRoute(mailstore.SendRouteKindMailgun, mailstore.RouteSettings{
		Region:          ptr("us"),
		BaseURL:         ptr(base),
		MaxMessageBytes: 25_000_000,
	})
}

var mailgunSecrets = &mailstore.RouteSecrets{Kind: "mailgun", APIKey: "key-1", WebhookSigningKey: "sign"}

func TestMailgunMimeRequestShape(t *testing.T) {
	base, api := startAPI(t, http.StatusOK, func(*captured) string {
		return jsonText(t, map[string]string{"id": "<mg-1@example.com>", "message": "Queued. Thank you."})
	})
	to := []string{"bob@x.test", "carol@y.test"}
	got := deliver(t, mailgunRoute(base), mailgunSecrets, testContext(maildns.NewFakeDns(), true),
		"alice@example.com", to)
	for _, address := range to {
		want := Accept(ptr("<mg-1@example.com>"))
		if !reflect.DeepEqual(got[address], want) {
			t.Fatal(got)
		}
	}
	requests := api.all()
	if len(requests) != 1 {
		t.Fatalf("%d requests", len(requests))
	}
	request := requests[0]
	if request.method != "POST" || request.path != "/v3/example.com/messages.mime" {
		t.Fatal(request.method, request.path)
	}
	if auth := request.headers.Get("Authorization"); auth !=
		"Basic "+base64.StdEncoding.EncodeToString([]byte("api:key-1")) {
		t.Fatal(auth)
	}
	contentType := request.headers.Get("Content-Type")
	media, params, err := mime.ParseMediaType(contentType)
	if err != nil || media != "multipart/form-data" {
		t.Fatal(contentType, err)
	}
	reader := mimemultipart.NewReader(bytes.NewReader(request.body), params["boundary"])
	var fields [][2]string
	for {
		part, err := reader.NextPart()
		if err == io.EOF {
			break
		}
		if err != nil {
			t.Fatal(err)
		}
		value, _ := io.ReadAll(part)
		fields = append(fields, [2]string{part.FormName(), string(value)})
	}
	want := [][2]string{{"to", "bob@x.test"}, {"to", "carol@y.test"}, {"message", testRaw}}
	if !reflect.DeepEqual(fields, want) {
		t.Fatalf("%q", fields)
	}
}

func TestHTTP429IsDeferred(t *testing.T) {
	to := []string{"bob@x.test", "carol@y.test"}
	send := func(base string) outcomes {
		return deliver(t, mailgunRoute(base), mailgunSecrets, testContext(maildns.NewFakeDns(), true),
			"alice@example.com", to)
	}
	base, _ := startAPI(t, http.StatusTooManyRequests, func(*captured) string { return "slow down" })
	got := send(base)
	for _, address := range to {
		if !deferredWith(got[address], "429") {
			t.Fatal(got)
		}
	}

	base, _ = startAPI(t, http.StatusBadGateway, func(*captured) string { return "" })
	got = send(base)
	for _, outcome := range got {
		// A provider's server error is temporary, not the route's fault.
		if !deferredWith(outcome, "502") || outcome.RouteError {
			t.Fatal(got)
		}
	}

	// 4xx: bounced, with the body as the response.
	base, _ = startAPI(t, http.StatusBadRequest, func(*captured) string { return `{"message":"bad to"}` })
	got = send(base)
	for _, outcome := range got {
		if !bouncedWith(outcome, "bad to") {
			t.Fatal(got)
		}
	}

	// Nothing listening: deferred.
	listener, err := net.Listen("tcp", "127.0.0.1:0")
	if err != nil {
		t.Fatal(err)
	}
	closed := "http://" + listener.Addr().String()
	_ = listener.Close()
	got = send(closed)
	for _, outcome := range got {
		if outcome.Kind != Deferred {
			t.Fatal(got)
		}
	}
}

func TestSesRawRequestSignedAndBatchedBy50(t *testing.T) {
	base, api := startAPI(t, http.StatusOK, func(request *captured) string {
		return jsonText(t, map[string]string{"MessageId": fmt.Sprintf("ses-%d", len(request.body))})
	})
	var to []string
	for n := range 120 {
		to = append(to, fmt.Sprintf("user%d@x.test", n))
	}
	ses := testRoute(mailstore.SendRouteKindSes, mailstore.RouteSettings{
		Region:          ptr("us-east-1"),
		BaseURL:         ptr(base),
		MaxMessageBytes: 40_000_000,
	})
	credentials := files.SigV4Credentials{AccessKeyID: "AKIDEXAMPLE",
		SecretAccessKey: "wJalrXUtnFEMI/K7MDENG+bPxRfiCYEXAMPLEKEY"}
	secrets := &mailstore.RouteSecrets{Kind: "ses", AccessKeyID: credentials.AccessKeyID,
		SecretAccessKey: credentials.SecretAccessKey}
	got := deliver(t, ses, secrets, testContext(maildns.NewFakeDns(), true), "alice@example.com", to)
	for _, outcome := range got {
		if !isAccepted(outcome) {
			t.Fatal(got)
		}
	}
	type sesBody struct {
		Destination struct{ ToAddresses []string }
		Content     struct{ Raw struct{ Data string } }
	}
	var sizes []int
	var seen []string
	for _, request := range api.all() {
		var body sesBody
		if err := json.Unmarshal(request.body, &body); err != nil {
			t.Fatal(err)
		}
		sizes = append(sizes, len(body.Destination.ToAddresses))
		seen = append(seen, body.Destination.ToAddresses...)
		if request.method != "POST" || request.path != "/v2/email/outbound-emails" {
			t.Fatal(request.method, request.path)
		}
		if data, err := base64.StdEncoding.DecodeString(body.Content.Raw.Data); err != nil || string(data) != testRaw {
			t.Fatalf("%q %v", data, err)
		}
		authorization := request.headers.Get("Authorization")
		if !strings.HasPrefix(authorization, "AWS4-HMAC-SHA256 ") ||
			!strings.Contains(authorization, "Credential=AKIDEXAMPLE/") ||
			!strings.Contains(authorization, "/us-east-1/ses/aws4_request") {
			t.Fatal(authorization)
		}
		// Sign the received request again: the signature covers what was sent.
		now, err := time.Parse("20060102T150405Z", request.headers.Get("X-Amz-Date"))
		if err != nil {
			t.Fatal(err)
		}
		_, signed, _ := strings.Cut(authorization, "SignedHeaders=")
		signed, _, _ = strings.Cut(signed, ",")
		var headers [][2]string
		for _, name := range strings.Split(signed, ";") {
			switch name {
			case "x-amz-date", "x-amz-content-sha256":
			case "host":
				headers = append(headers, [2]string{name, request.host})
			default:
				headers = append(headers, [2]string{name, request.headers.Get(name)})
			}
		}
		if !slices.ContainsFunc(headers, func(h [2]string) bool { return h[0] == "host" }) {
			t.Fatal("host is not signed: " + signed)
		}
		sum := sha256.Sum256(request.body)
		payloadHash := hex.EncodeToString(sum[:])
		if request.headers.Get("X-Amz-Content-Sha256") != payloadHash {
			t.Fatal("payload hash")
		}
		expected := files.SigV4Authorization("ses", "us-east-1", credentials, files.SigV4Request{
			Method: "POST", Path: "/v2/email/outbound-emails", PayloadHash: payloadHash, Now: now}, &headers)
		if authorization != expected {
			t.Fatalf("%s\n%s", authorization, expected)
		}
	}
	if !slices.Equal(sizes, []int{50, 50, 20}) {
		t.Fatal(sizes)
	}
	if !slices.Equal(seen, to) {
		t.Fatal("every recipient once, in order: ", seen)
	}
}

func TestCloudflareSendRawShape(t *testing.T) {
	base, api := startAPI(t, http.StatusOK, func(*captured) string {
		return jsonText(t, map[string]any{
			"success":  true,
			"errors":   []any{},
			"messages": []any{},
			"result": map[string]any{
				"delivered":             []string{"bob@x.test"},
				"queued":                []string{"carol@y.test"},
				"permanent_bounces":     []string{"gone@z.test"},
				"suppressed_recipients": []string{},
				"message_id":            "<cf-1@example.com>",
			},
		})
	})
	cloudflare := testRoute(mailstore.SendRouteKindCloudflare, mailstore.RouteSettings{
		AccountID:       ptr("0123456789abcdef0123456789abcdef"),
		BaseURL:         ptr(base),
		MaxMessageBytes: 26_214_400,
	})
	secrets := &mailstore.RouteSecrets{Kind: "cloudflare", APIToken: "cf-token", EventSecret: "events"}
	to := []string{"bob@x.test", "carol@y.test", "gone@z.test"}
	got := deliver(t, cloudflare, secrets, testContext(maildns.NewFakeDns(), true), "alice@example.com", to)
	want := Accept(ptr("<cf-1@example.com>"))
	if !reflect.DeepEqual(got["bob@x.test"], want) || !reflect.DeepEqual(got["carol@y.test"], want) ||
		got["gone@z.test"].Kind != Bounced {
		t.Fatal(got)
	}
	requests := api.all()
	if len(requests) != 1 {
		t.Fatalf("%d requests", len(requests))
	}
	request := requests[0]
	if request.method != "POST" ||
		request.path != "/accounts/0123456789abcdef0123456789abcdef/email/sending/send_raw" {
		t.Fatal(request.method, request.path)
	}
	if auth := request.headers.Get("Authorization"); auth != "Bearer cf-token" {
		t.Fatal(auth)
	}
	var body map[string]any
	if err := json.Unmarshal(request.body, &body); err != nil {
		t.Fatal(err)
	}
	wantBody := map[string]any{
		"from":         "alice@example.com",
		"recipients":   []any{"bob@x.test", "carol@y.test", "gone@z.test"},
		"mime_message": testRaw,
	}
	if !reflect.DeepEqual(body, wantBody) {
		t.Fatal(body)
	}
}

func TestBaseURLOnlyForInstanceRoutes(t *testing.T) {
	// A workspace route never has a base URL (the repository clears it); if one is there, the adapter still calls
	// the provider's own host.
	settings := &mailstore.RouteSettings{Region: ptr("eu"), BaseURL: ptr("http://10.0.0.5/")}
	check := func(kind mailstore.SendRouteKind, allowPrivate bool, want string) {
		t.Helper()
		base, problem := APIBase(kind, settings, allowPrivate)
		if problem != "" || base != want {
			t.Fatalf("%s: %q %q, want %q", kind, base, problem, want)
		}
	}
	check(mailstore.SendRouteKindMailgun, false, "https://api.eu.mailgun.net")
	check(mailstore.SendRouteKindMailgun, true, "http://10.0.0.5")
	settings.Region = ptr("au")
	check(mailstore.SendRouteKindMailgun, false, "https://api.au.mailgun.net")
	settings.Region = ptr("eu-west-1")
	check(mailstore.SendRouteKindSes, false, "https://email.eu-west-1.amazonaws.com")
	settings.Region = ptr("evil.example/x")
	if _, problem := APIBase(mailstore.SendRouteKindSes, settings, false); problem == "" {
		t.Fatal("a region that is not a host label is refused")
	}
	check(mailstore.SendRouteKindCloudflare, false, "https://api.cloudflare.com/client/v4")
}

func TestMailgunRouteErrorsAreDeferred(t *testing.T) {
	to := []string{"bob@x.test", "carol@y.test"}
	for _, c := range []struct {
		status int
		body   string
	}{
		{http.StatusUnauthorized, "Forbidden"},
		{http.StatusNotFound, `{"message":"Domain not found: example.com"}`},
	} {
		base, _ := startAPI(t, c.status, func(*captured) string { return c.body })
		got := deliver(t, mailgunRoute(base), mailgunSecrets, testContext(maildns.NewFakeDns(), true),
			"alice@example.com", to)
		for _, address := range to {
			if !deferredWith(got[address], "Route error") || !got[address].RouteError {
				t.Fatalf("%d: %v", c.status, got)
			}
		}
	}
}

func TestSesRouteErrorsAreDeferred(t *testing.T) {
	base, _ := startAPI(t, http.StatusBadRequest, func(*captured) string {
		return jsonText(t, map[string]string{"message": "Email address is not verified. The following identities " +
			"failed the check in region US-EAST-1: alice@example.com"})
	})
	ses := testRoute(mailstore.SendRouteKindSes, mailstore.RouteSettings{
		Region:          ptr("us-east-1"),
		BaseURL:         ptr(base),
		MaxMessageBytes: 40_000_000,
	})
	secrets := &mailstore.RouteSecrets{Kind: "ses", AccessKeyID: "AKIDEXAMPLE", SecretAccessKey: "secret"}
	got := deliver(t, ses, secrets, testContext(maildns.NewFakeDns(), true), "alice@example.com",
		[]string{"bob@x.test"})
	if !deferredWith(got["bob@x.test"], "Route error") {
		t.Fatal(got)
	}
}

func TestMailgunSendsForTheFromDomainAsALabel(t *testing.T) {
	base, api := startAPI(t, http.StatusOK, func(*captured) string {
		return jsonText(t, map[string]string{"id": "<mg-2@x>"})
	})
	// The envelope sender may be a provider's or a bounce address: not the API domain.
	got := deliverFrom(t, mailgunRoute(base), mailgunSecrets, testContext(maildns.NewFakeDns(), true),
		"bounces@mg.provider.test", "Bücher.example", []string{"bob@x.test"})
	if !isAccepted(got["bob@x.test"]) {
		t.Fatal(got)
	}
	if path := api.all()[0].path; path != "/v3/xn--bcher-kva.example/messages.mime" {
		t.Fatal(path)
	}
}

func TestProviderHeadersPerKind(t *testing.T) {
	settings := &mailstore.RouteSettings{Stream: ptr("outbound")}
	pairs := func(kind mailstore.SendRouteKind) []Header { return ProviderHeaders(kind, settings, "corr-1") }
	for kind, want := range map[mailstore.SendRouteKind][]Header{
		mailstore.SendRouteKindPostmark: {{"X-PM-KeepID", "true"}, {"X-PM-TrackLinks", "None"},
			{"X-PM-Message-Stream", "outbound"}, {"X-PM-Metadata-orbit", "corr-1"}},
		mailstore.SendRouteKindMailgun: {{"X-Mailgun-Track", "no"},
			{"X-Mailgun-Variables", `{"orbit":"corr-1"}`}},
		mailstore.SendRouteKindResend:    {{"Resend-Idempotency-Key", "corr-1"}},
		mailstore.SendRouteKindPostshiba: {{"X-SMTPAPI", `{"unique_args":{"orbit":"corr-1"}}`}},
	} {
		if got := pairs(kind); !reflect.DeepEqual(got, want) {
			t.Fatalf("%s: %v", kind, got)
		}
	}
	for _, kind := range []mailstore.SendRouteKind{mailstore.SendRouteKindDirect, mailstore.SendRouteKindSmtp,
		mailstore.SendRouteKindSes, mailstore.SendRouteKindCloudflare} {
		if got := pairs(kind); len(got) != 0 {
			t.Fatalf("%s: %v", kind, got)
		}
	}
	// Postmark's default stream; a correlation with a line break cannot add a header.
	headers := ProviderHeaders(mailstore.SendRouteKindPostmark, &mailstore.RouteSettings{}, "a\r\nBcc: x@evil.test")
	if !slices.Contains(headers, Header{"X-PM-Message-Stream", "outbound"}) {
		t.Fatal(headers)
	}
	for _, h := range headers {
		if strings.ContainsAny(h.Value, "\r\n") {
			t.Fatal(headers)
		}
	}

	prefixed := WithProviderHeaders(pairs(mailstore.SendRouteKindResend), []byte(testRaw))
	if string(prefixed) != "Resend-Idempotency-Key: corr-1\r\n"+testRaw {
		t.Fatalf("%q", prefixed)
	}
}
