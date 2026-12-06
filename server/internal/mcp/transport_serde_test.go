package mcp

import (
	"bytes"
	"fmt"
	"io"
	"math/rand"
	"net"
	"net/http"
	"os"
	"strconv"
	"strings"
	"testing"
	"time"
)

// serdeUntagged marks a body that the 0.5.1 parser buffers but that is no JSON-RPC message: it answers
// "data did not match any variant of untagged enum JsonRpcMessage", even with trailing bytes.
const serdeUntagged = "data did not match any variant of untagged enum JsonRpcMessage"

// serdeCases hold texts captured from the 0.5.1 server (rmcp 3.5.0, serde_json 1.0.151): a 415 body
// is "fail to deserialize request body " + want. An empty want is a JSON-RPC message that the 0.5.1 server accepted.
// Refresh them with MCP_SERDE_PROBE_CAPTURE=1 (see TestSerdeAgainstRust).
var serdeCases = []struct{ body, want string }{
	{"", "EOF while parsing a value at line 1 column 0"},
	{"   ", "EOF while parsing a value at line 1 column 3"},
	{"\n\n \t\r\n", "EOF while parsing a value at line 4 column 0"},
	{`{"jsonrpc":"2.0","id":1`, "EOF while parsing an object at line 1 column 23"},
	{`{"a":1`, "EOF while parsing an object at line 1 column 6"},
	{`[1,2`, "EOF while parsing a list at line 1 column 4"},
	{`"abc`, "EOF while parsing a string at line 1 column 4"},
	{`-`, "EOF while parsing a value at line 1 column 1"},
	{`[-`, "EOF while parsing a value at line 1 column 2"},
	{`tr`, "EOF while parsing a value at line 1 column 2"},
	{`nul`, "EOF while parsing a value at line 1 column 3"},
	{`fals`, "EOF while parsing a value at line 1 column 4"},
	{`tru`, "EOF while parsing a value at line 1 column 3"},
	{`nul `, "expected ident at line 1 column 4"},
	{`fals e`, "expected ident at line 1 column 5"},
	{`trUe`, "expected ident at line 1 column 3"},
	{`nulll`, serdeUntagged},
	{`x`, "expected value at line 1 column 1"},
	{`]`, "expected value at line 1 column 1"},
	{`}`, "expected value at line 1 column 1"},
	{`,`, "expected value at line 1 column 1"},
	{`{"a" 1}`, "expected `:` at line 1 column 6"},
	{`{"a"`, "EOF while parsing an object at line 1 column 4"},
	{`{"a":`, "EOF while parsing a value at line 1 column 5"},
	{`{"a":1 "b":2}`, "expected `,` or `}` at line 1 column 8"},
	{`[1 2]`, "expected `,` or `]` at line 1 column 4"},
	{`{"a":1,}`, "trailing comma at line 1 column 8"},
	{`[1,]`, "trailing comma at line 1 column 4"},
	{`[1,`, "EOF while parsing a value at line 1 column 3"},
	{`{"a":1,`, "EOF while parsing a value at line 1 column 7"},
	{`{"a":1, }`, "trailing comma at line 1 column 9"},
	{`[1, ]`, "trailing comma at line 1 column 5"},
	{`{1:2}`, "key must be a string at line 1 column 2"},
	{`{"a":1,2:3}`, "key must be a string at line 1 column 8"},
	{`{,}`, "key must be a string at line 1 column 2"},
	{`[,]`, "expected value at line 1 column 2"},
	{`{"a":1,,"b":2}`, "key must be a string at line 1 column 8"},
	{`"\x"`, "invalid escape at line 1 column 3"},
	{`"\`, "EOF while parsing a string at line 1 column 2"},
	{`"\u12"`, "EOF while parsing a string at line 1 column 6"},
	{`"\u12G4"`, "invalid escape at line 1 column 7"},
	{`"\uDE00"`, "lone leading surrogate in hex escape at line 1 column 7"},
	{`"\uD83D"`, "unexpected end of hex escape at line 1 column 8"},
	{`"\uD83Dx"`, "unexpected end of hex escape at line 1 column 8"},
	{`"\uD83D\n"`, "unexpected end of hex escape at line 1 column 9"},
	{`"\uD83D\u0041"`, "lone leading surrogate in hex escape at line 1 column 13"},
	{`"\uD83D\uDE00"`, serdeUntagged},
	{`"\uD83D\u12"`, "EOF while parsing a string at line 1 column 12"},
	{`"\u00e9\u0000"`, serdeUntagged},
	{`"\/\b\f\n\r\t\"\\"`, serdeUntagged},
	{"\"a\x01b\"", "control character (\\u0000-\\u001F) found while parsing a string at line 1 column 3"},
	{"\"a\nb\"", "control character (\\u0000-\\u001F) found while parsing a string at line 2 column 0"},
	{"\"a\tb\"", "control character (\\u0000-\\u001F) found while parsing a string at line 1 column 3"},
	{"\"\x1f\"", "control character (\\u0000-\\u001F) found while parsing a string at line 1 column 2"},
	{"\"\x7f\"", serdeUntagged},
	{"\"\xc3\"", "invalid unicode code point at line 1 column 3"},
	{"\"\xff\"", "invalid unicode code point at line 1 column 3"},
	{"\"\xed\xa0\x80\"", "invalid unicode code point at line 1 column 5"},
	{"\"ok\xc3\xa9\"", serdeUntagged},
	{"\xff", "expected value at line 1 column 1"},
	{"\xc3\xa9", "expected value at line 1 column 1"},
	{"\xef\xbb\xbf{\"jsonrpc\":\"2.0\"}", "expected value at line 1 column 1"},
	{`01`, "invalid number at line 1 column 2"},
	{`00`, "invalid number at line 1 column 2"},
	{`-01`, "invalid number at line 1 column 3"},
	{`1.`, "EOF while parsing a value at line 1 column 2"},
	{`1.e5`, "invalid number at line 1 column 3"},
	{`1e`, "EOF while parsing a value at line 1 column 2"},
	{`1e+`, "EOF while parsing a value at line 1 column 3"},
	{`1E-`, "EOF while parsing a value at line 1 column 3"},
	{`1ea`, "invalid number at line 1 column 3"},
	{`1e400`, "number out of range at line 1 column 5"},
	{`-1e400`, "number out of range at line 1 column 6"},
	{`1e-400`, serdeUntagged},
	{`0e400`, serdeUntagged},
	{`1.5e308`, serdeUntagged},
	{`2e308`, "number out of range at line 1 column 5"},
	{`18446744073709551616`, serdeUntagged},
	{`-9223372036854775809`, serdeUntagged},
	{`99999999999999999999999999999999999`, serdeUntagged},
	{"1" + strings.Repeat("0", 400), "number out of range at line 1 column 401"},
	{"1" + strings.Repeat("0", 300) + ".5e10", "number out of range at line 1 column 306"},
	{`1e2147483648`, "number out of range at line 1 column 12"},
	{`0e99999999999`, serdeUntagged},
	{`1e-99999999999`, serdeUntagged},
	{`.5`, "expected value at line 1 column 1"},
	{`+1`, "expected value at line 1 column 1"},
	{`-a`, "invalid number at line 1 column 2"},
	{`1x`, serdeUntagged},
	{`[1.5x]`, "expected `,` or `]` at line 1 column 5"},
	{`{"a":1.}`, "invalid number at line 1 column 8"},
	{strings.Repeat("[", 127) + strings.Repeat("]", 127), serdeUntagged},
	{strings.Repeat("[", 128) + strings.Repeat("]", 128), "recursion limit exceeded at line 1 column 128"},
	{strings.Repeat("[", 200), "recursion limit exceeded at line 1 column 128"},
	{strings.Repeat(`{"a":`, 128) + "1" + strings.Repeat("}", 128), "recursion limit exceeded at line 1 column 636"},
	{"{\n  \"jsonrpc\": \"2.0\",\n  \"id\": 1,\n  \"method\" \"ping\"\n}", "expected `:` at line 4 column 12"},
	{"{\r\n\t\"a\": [1,\n 2,\n ]\n}", "trailing comma at line 4 column 2"},
	{"\n\n\n   x", "expected value at line 4 column 4"},
	{"[\n1,\n2\n", "EOF while parsing a list at line 4 column 0"},
	{"\"line\none\"", "control character (\\u0000-\\u001F) found while parsing a string at line 2 column 0"},
	{`{"jsonrpc":"2.0","id":1,"method":"ping"} x`, "trailing characters at line 1 column 42"},
	{"{\"jsonrpc\":\"2.0\",\"id\":1,\"method\":\"ping\"}\n\n  }", "trailing characters at line 3 column 3"},
	{`{"jsonrpc":"2.0","id":1,"method":"ping"}{}`, "trailing characters at line 1 column 41"},
	{`{"a":1} x`, serdeUntagged},
	{`[] x`, serdeUntagged},
	{`null`, serdeUntagged},
	{`true false`, serdeUntagged},
}

func TestSerdeParse(t *testing.T) {
	for _, c := range serdeCases {
		body := []byte(c.body)
		end, got := serdeParse(body)
		if got == "" && c.want == serdeUntagged {
			continue
		}
		if got == "" {
			got = serdeTrailing(body, end)
		}
		if got != c.want {
			t.Errorf("body %q\n got  %q\n want %q", c.body, got, c.want)
		}
	}
}

// TestSerdeAgainstRust compares serdeParse with a running Orbit 0.5.1 server (the last Rust release):
//
//	MCP_SERDE_PROBE_URL=http://127.0.0.1:24222/mcp MCP_SERDE_PROBE_TOKENS=tok1,tok2 go test -run TestSerdeAgainstRust
//
// The server rate limits each token and each client address, so the probe rotates the tokens and
// sends from 127.0.0.10-29, and waits out a 429. MCP_SERDE_PROBE_N sets the number of generated
// bodies (default 3000), MCP_SERDE_PROBE_SEED the generator seed (default 1).
func TestSerdeAgainstRust(t *testing.T) {
	url := os.Getenv("MCP_SERDE_PROBE_URL")
	if url == "" {
		t.Skip("MCP_SERDE_PROBE_URL not set")
	}
	tokens := strings.Split(os.Getenv("MCP_SERDE_PROBE_TOKENS"), ",")
	n, seed := 3000, int64(1)
	fmt.Sscan(os.Getenv("MCP_SERDE_PROBE_N"), &n)
	fmt.Sscan(os.Getenv("MCP_SERDE_PROBE_SEED"), &seed)
	bodies := make([][]byte, 0, n+len(serdeCases))
	for _, c := range serdeCases {
		bodies = append(bodies, []byte(c.body))
	}
	rng := rand.New(rand.NewSource(seed))
	for len(bodies) < cap(bodies) {
		bodies = append(bodies, serdeMutate(rng))
	}
	clients := make([]*http.Client, 20)
	for k := range clients {
		local := &net.TCPAddr{IP: net.IPv4(127, 0, 0, byte(10+k))}
		dialer := &net.Dialer{LocalAddr: local}
		clients[k] = &http.Client{Transport: &http.Transport{DialContext: dialer.DialContext}}
	}
	if os.Getenv("MCP_SERDE_PROBE_CAPTURE") != "" {
		for k, c := range serdeCases {
			fmt.Printf("\t{%q, %q},\n", c.body, serdeRust(t, clients[k%len(clients)], url, tokens[k%len(tokens)], []byte(c.body)))
		}
		return
	}
	counts := map[string]int{}
	for k, body := range bodies {
		rust := serdeRust(t, clients[k%len(clients)], url, tokens[k%len(tokens)], body)
		end, mine := serdeParse(body)
		switch {
		case rust == "":
			// The 0.5.1 server accepted the body: buffering and the trailing check passed.
			if mine == "" {
				mine = serdeTrailing(body, end)
			}
			if mine != "" {
				t.Errorf("body %q: Rust accepted it, Go says %q", body, mine)
			}
			counts["accepted"]++
		case rust == "data did not match any variant of untagged enum JsonRpcMessage":
			if mine != "" {
				t.Errorf("body %q: Rust buffered it, Go says %q", body, mine)
			}
			counts["untagged"]++
		case mine == "":
			if trailing := serdeTrailing(body, end); trailing != rust {
				t.Errorf("body %q\n rust %q\n go   %q (trailing)", body, rust, trailing)
			}
			counts["trailing"]++
		default:
			if mine != rust {
				t.Errorf("body %q\n rust %q\n go   %q", body, rust, mine)
			}
			counts[rust[:strings.Index(rust, " at line ")]]++
		}
	}
	t.Logf("compared %d bodies: %v", len(bodies), counts)
}

// serdeRust posts body and returns the parser text of a 415, or "" for any other status.
func serdeRust(t *testing.T, client *http.Client, url, token string, body []byte) string {
	t.Helper()
	for {
		req, _ := http.NewRequest(http.MethodPost, url, bytes.NewReader(body))
		req.Header.Set("Authorization", "Bearer "+token)
		req.Header.Set("Accept", "application/json, text/event-stream")
		req.Header.Set("Content-Type", "application/json")
		resp, err := client.Do(req)
		if err != nil {
			t.Fatal(err)
		}
		text, _ := io.ReadAll(resp.Body)
		resp.Body.Close()
		switch resp.StatusCode {
		case http.StatusTooManyRequests:
			wait, _ := strconv.Atoi(resp.Header.Get("Retry-After"))
			t.Logf("429, waiting %d s", wait)
			time.Sleep(time.Duration(wait+1) * time.Second)
			continue
		case http.StatusUnauthorized, http.StatusForbidden:
			t.Fatalf("token %q refused: %d %s", token, resp.StatusCode, text)
		case http.StatusUnsupportedMediaType:
			const prefix = "fail to deserialize request body "
			if !bytes.HasPrefix(text, []byte(prefix)) {
				t.Fatalf("415 without serde prefix: %q", text)
			}
			return string(text[len(prefix):])
		}
		return ""
	}
}

var serdeSeeds = []string{
	`{"jsonrpc":"2.0","id":1,"method":"ping"}`,
	`{"jsonrpc":"2.0","method":"notifications/initialized"}`,
	`{"jsonrpc":"2.0","id":"a\u00e9\ud83d\ude00\n","result":{}}`,
	"[1, -2.5e-3, 1E+2, 0, -0, 18446744073709551615, 18446744073709551616, 1e308, 9e307, true, false, null]",
	"{\n  \"a\": [ {\"b\": \"c\\\\d\\/\"} ],\r\n\t\"e\": -1.0e10\n}",
	`["\u0041\uD834\uDD1E", "\uD800\uDBFF\uDC00 \u004G", "\x\/"]`,
	`[1, 2, ] {"a": 1, }`,
	"{\"jsonrpc\":\"2.0\",\"id\":7,\"method\":\"ping\"}\n\t x",
	"1.7976931348623157e308",
	"123456789012345678901234567890e280",
	"0.0000000000000000000000000001e330",
}

// serdeAlphabet holds the bytes that steer the parser into its branches.
const serdeAlphabet = "{}[]\",:\\/ \n\t\r0123456789-+.eEtrufalsnbu\x00\x1f\x7f\xc3\xa9\xed\xa0\x80\xf0\x9f\xffx"

func serdeMutate(rng *rand.Rand) []byte {
	switch rng.Intn(10) {
	case 0: // nesting around the recursion limit
		d := 120 + rng.Intn(12)
		if rng.Intn(2) == 0 {
			return []byte(strings.Repeat(`{"a":`, d) + "1" + strings.Repeat("}", d))
		}
		return []byte(strings.Repeat("[", d) + strings.Repeat("]", d))
	case 1: // random short string from the alphabet
		b := make([]byte, rng.Intn(12))
		for k := range b {
			b[k] = serdeAlphabet[rng.Intn(len(serdeAlphabet))]
		}
		return b
	}
	b := []byte(serdeSeeds[rng.Intn(len(serdeSeeds))])
	for m := 1 + rng.Intn(3); m > 0; m-- {
		pos := 0
		if len(b) > 0 {
			pos = rng.Intn(len(b))
		}
		c := serdeAlphabet[rng.Intn(len(serdeAlphabet))]
		switch rng.Intn(4) {
		case 0: // replace
			if len(b) > 0 {
				b[pos] = c
			}
		case 1: // insert
			b = append(b[:pos], append([]byte{c}, b[pos:]...)...)
		case 2: // delete
			if len(b) > 0 {
				b = append(b[:pos], b[pos+1:]...)
			}
		case 3: // truncate
			b = b[:pos]
		}
	}
	return b
}
