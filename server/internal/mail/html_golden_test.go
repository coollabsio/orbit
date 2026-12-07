package mail

// Golden parity of the HTML functions of html.go and compose.go. The goldens were made by Orbit 0.5.1 (tag
// v0.5.1): the Go output must equal them, so do not regenerate them from Go output.
//
// The inputs come from testdata/html/gen_cases.go. The corpus is stored gzipped:
//
//	cd server/internal/mail/testdata/html && gzip -9 -f -n cases.json golden.json   (from the repository root)

import (
	"compress/gzip"
	"encoding/json"
	"fmt"
	"os"
	"strconv"
	"strings"
	"testing"
)

type htmlGolden struct {
	EmptyDocument string `json:"empty_document"`
	Cases         []struct {
		Name               string `json:"name"`
		CleanHTML          string `json:"clean_html"`
		CleanOutgoingHTML  string `json:"clean_outgoing_html"`
		HTMLToText         string `json:"html_to_text"`
		Render             goldenRendered
		RenderProxy        goldenRendered `json:"render_proxy"`
		RenderTextDocument string         `json:"render_text_document"`
		QuoteReply         string         `json:"quote_reply"`
		QuoteReplyText     string         `json:"quote_reply_text"`
		ForwardBlock       string         `json:"forward_block"`
	} `json:"cases"`
	CSP    []string `json:"csp"`
	Dates  []string `json:"dates"`
	Nonces []string `json:"nonces"`
}

type goldenRendered struct {
	HTML    string `json:"html"`
	Blocked int    `json:"blocked"`
}

const (
	goldenNonce = "r4nd0mN0nce"
	goldenFrom  = "Ann <ann@x.test> & \"Co\""
	goldenDate  = 1_794_000_000
)

func goldenOptions(proxy bool, nonce string) RenderOptions {
	opts := RenderOptions{
		CidURL: func(cid string) (string, bool) {
			if strings.Contains(cid, "missing") {
				return "", false
			}
			return "https://orbit.test/att?cid=" + cid + "&n=" + strconv.Itoa(len(cid)), true
		},
		Nonce: nonce,
	}
	if proxy {
		opts.ProxyURL = func(url string) string { return "https://orbit.test/image?u=" + url + "&sig=s" }
	}
	return opts
}

var goldenShrinker = strings.NewReplacer(frameScript, "{{FRAME_SCRIPT}}", darkCSS, "{{DARK_CSS}}", baseCSS, "{{BASE_CSS}}")

func readJSON(t *testing.T, path string, value any) {
	t.Helper()
	file, err := os.Open(path)
	if err != nil {
		t.Fatal(err)
	}
	defer file.Close()
	var decoder *json.Decoder
	if strings.HasSuffix(path, ".gz") {
		reader, err := gzip.NewReader(file)
		if err != nil {
			t.Fatal(err)
		}
		decoder = json.NewDecoder(reader)
	} else {
		decoder = json.NewDecoder(file)
	}
	if err := decoder.Decode(value); err != nil {
		t.Fatal(err)
	}
}

func TestHTMLGolden(t *testing.T) {
	var cases []struct{ Name, HTML string }
	var misc struct {
		CSP    [][3]string `json:"csp"`
		Dates  []int64     `json:"dates"`
		Nonces []string    `json:"nonces"`
	}
	var golden htmlGolden
	// HTML_GOLDEN_CASES and HTML_GOLDEN_FILE point the test at a larger corpus made outside the repository (see
	// gen_cases.go: FUZZ_CASES, FUZZ_SEED and CASES_OUT).
	casesPath, goldenPath := "testdata/html/cases.json.gz", "testdata/html/golden.json.gz"
	if path := os.Getenv("HTML_GOLDEN_CASES"); path != "" {
		casesPath, goldenPath = path, os.Getenv("HTML_GOLDEN_FILE")
	}
	readJSON(t, casesPath, &cases)
	readJSON(t, "testdata/html/misc.json", &misc)
	readJSON(t, goldenPath, &golden)
	if len(cases) != len(golden.Cases) {
		t.Fatalf("%d cases, %d goldens: regenerate the goldens", len(cases), len(golden.Cases))
	}

	if got := RenderDocument("", goldenOptions(false, goldenNonce)).HTML; got != golden.EmptyDocument {
		t.Errorf("empty document\n got: %q\nwant: %q", got, golden.EmptyDocument)
	}

	failures := map[string][]string{}
	check := func(function, name, got, want string) {
		if got != want {
			failures[function] = append(failures[function], name)
			if os.Getenv("GOLDEN_VERBOSE") != "" {
				t.Errorf("%s %s\n got: %q\nwant: %q", function, name, got, want)
			}
		}
	}
	for i, c := range cases {
		want := golden.Cases[i]
		if want.Name != c.Name {
			t.Fatalf("case %d is %q, golden %q: regenerate the goldens", i, c.Name, want.Name)
		}
		check("CleanHTML", c.Name, CleanHTML(c.HTML), want.CleanHTML)
		check("CleanOutgoingHTML", c.Name, CleanOutgoingHTML(c.HTML), want.CleanOutgoingHTML)
		check("HTMLToText", c.Name, HTMLToText(c.HTML), want.HTMLToText)
		for _, mode := range []struct {
			function string
			proxy    bool
			want     goldenRendered
		}{{"RenderDocument", false, want.Render}, {"RenderDocument(proxy)", true, want.RenderProxy}} {
			rendered := RenderDocument(c.HTML, goldenOptions(mode.proxy, goldenNonce))
			got := fmt.Sprintf("blocked=%d %s", rendered.BlockedRemoteImages, goldenShrinker.Replace(rendered.HTML))
			check(mode.function, c.Name, got, fmt.Sprintf("blocked=%d %s", mode.want.Blocked, mode.want.HTML))
		}
		check("RenderTextDocument", c.Name, goldenShrinker.Replace(RenderTextDocument(c.HTML, goldenNonce)), want.RenderTextDocument)
		check("QuoteReply", c.Name, QuoteReply(c.HTML, "fallback text", goldenFrom, goldenDate), want.QuoteReply)
		check("QuoteReply(text)", c.Name, QuoteReply("", c.HTML, goldenFrom, goldenDate), want.QuoteReplyText)
		check("ForwardBlock", c.Name, ForwardBlock(goldenFrom, goldenDate, c.HTML, "bob@x.test"), want.ForwardBlock)
	}
	for i, input := range misc.CSP {
		check("CspHeader", strconv.Itoa(i), CspHeader(input[0], input[1], input[2]), golden.CSP[i])
	}
	for i, date := range misc.Dates {
		check("ForwardBlock(date)", strconv.FormatInt(date, 10), ForwardBlock("a", date, "s", "t"), golden.Dates[i])
	}
	for i, nonce := range misc.Nonces {
		got := goldenShrinker.Replace(RenderDocument("<p>x</p>", goldenOptions(false, nonce)).HTML)
		check("RenderDocument(nonce)", strconv.Itoa(i), got, golden.Nonces[i])
	}
	for function, names := range failures {
		shown := names
		if len(shown) > 40 {
			shown = shown[:40]
		}
		t.Errorf("%s: %d of %d cases differ: %s", function, len(names), len(cases), strings.Join(shown, " "))
	}
}
