// Command d8b-webhooks-receiver is the webhook endpoint of the d8b-webhooks*.json scenarios: it records the
// deliveries that the Rust (A) and Go (B) servers of a diffharness replay send, and then compares them.
//
//	d8b-webhooks-receiver serve --listen 127.0.0.1:24225 --log /tmp/d8b-wh/received.jsonl
//	d8b-webhooks-receiver check --log /tmp/d8b-wh/received.jsonl
//
// serve answers by path: /ok… 200, /fail… 500, /gone… 410, /redirect… 302, /hang… 200 after 9 s. For each request
// it finds the delivery by its webhook-id in the replay's databases (SQLite /tmp/diffh-*/{a,b}/orbit.sqlite or
// Postgres diffh_{a,b}_*), which also tells the side, decrypts the subscription's signing secret with
// ORBIT_APP_KEY and checks the webhook-signature. check pairs the deliveries of the two sides by path, action and
// task, and compares their bodies byte for byte and their headers, with ids and times masked.
package main

import (
	"bufio"
	"crypto/hmac"
	"crypto/sha256"
	"database/sql"
	"encoding/base64"
	"encoding/hex"
	"encoding/json"
	"flag"
	"fmt"
	"io"
	"log"
	"net/http"
	"os"
	"os/exec"
	"path/filepath"
	"regexp"
	"sort"
	"strconv"
	"strings"
	"sync"
	"time"

	_ "github.com/jackc/pgx/v5/stdlib"

	"github.com/coollabsio/orbit/server/internal/platform/secretbox"
)

const pgServer = "postgres://orbit:orbit@127.0.0.1:15432/"

type record struct {
	Side       string              `json:"side"`
	Path       string              `json:"path"`
	Method     string              `json:"method"`
	Header     map[string][]string `json:"header"`
	Body       string              `json:"body"`
	Signature  string              `json:"signature"`
	ReceivedAt int64               `json:"received_at"`
}

func main() {
	if len(os.Args) < 2 {
		log.Fatal("usage: d8b-webhooks-receiver serve|check …")
	}
	flags := flag.NewFlagSet(os.Args[1], flag.ExitOnError)
	listen := flags.String("listen", "127.0.0.1:24225", "address to listen on")
	logPath := flags.String("log", "/tmp/d8b-wh/received.jsonl", "JSON lines of the received requests")
	_ = flags.Parse(os.Args[2:])
	switch os.Args[1] {
	case "serve":
		serve(*listen, *logPath)
	case "check":
		os.Exit(check(*logPath))
	default:
		log.Fatal("usage: d8b-webhooks-receiver serve|check …")
	}
}

func serve(listen, logPath string) {
	var key *[32]byte
	if text := os.Getenv("ORBIT_APP_KEY"); text != "" {
		decoded, err := base64.StdEncoding.DecodeString(strings.TrimSpace(text))
		if err != nil || len(decoded) != 32 {
			log.Fatal("ORBIT_APP_KEY is not 32 bytes of base64")
		}
		key = (*[32]byte)(decoded)
	}
	out, err := os.OpenFile(logPath, os.O_CREATE|os.O_APPEND|os.O_WRONLY, 0o600)
	if err != nil {
		log.Fatal(err)
	}
	var mu sync.Mutex
	var pending sync.WaitGroup
	handler := http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		body, _ := io.ReadAll(r.Body)
		rec := record{Path: r.URL.Path, Method: r.Method, Header: map[string][]string{}, Body: string(body),
			ReceivedAt: time.Now().UnixMilli()}
		for name, values := range r.Header {
			rec.Header[strings.ToLower(name)] = values
		}
		rec.Header["host"] = []string{r.Host}
		// Answer first: the lookup in the replay databases must not slow the sender down.
		eventID, timestamp, signature := r.Header.Get("webhook-id"), r.Header.Get("webhook-timestamp"),
			r.Header.Get("webhook-signature")
		pending.Add(1)
		go func() {
			defer pending.Done()
			rec.Side, rec.Signature = verify(key, eventID, timestamp, signature, rec.Path, rec.Body)
			line, _ := json.Marshal(rec)
			mu.Lock()
			out.Write(append(line, '\n'))
			mu.Unlock()
		}()
		switch {
		case strings.HasPrefix(r.URL.Path, "/fail"):
			w.WriteHeader(500)
		case strings.HasPrefix(r.URL.Path, "/gone"):
			w.WriteHeader(410)
		case strings.HasPrefix(r.URL.Path, "/redirect"):
			w.Header().Set("Location", "/ok")
			w.WriteHeader(302)
		case strings.HasPrefix(r.URL.Path, "/hang"):
			time.Sleep(9 * time.Second)
			w.WriteHeader(200)
		default:
			w.WriteHeader(200)
		}
	})
	log.Printf("listening on %s", listen)
	log.Fatal(http.ListenAndServe(listen, handler))
}

// verify finds the delivery's subscription secret in the replay databases and checks the signature: the side
// ("a", "b" or "?") and "valid", "invalid" or why it was not checked.
func verify(key *[32]byte, eventID, timestamp, signature, path, body string) (string, string) {
	if key == nil {
		return "?", "no ORBIT_APP_KEY"
	}
	clean := strings.ReplaceAll(path, "'", "")
	query := "SELECT s.signing_secret FROM webhook_deliveries d JOIN webhook_subscriptions s ON s.id = d.subscription_id " +
		"WHERE d.event_id = '" + strings.ReplaceAll(eventID, "'", "") + "' AND (s.url LIKE '%" + clean + "' OR s.url LIKE '%" +
		clean + "?%')"
	side, sealed := findSecret(query)
	if sealed == nil {
		return side, "subscription not found"
	}
	secret, err := secretbox.DecryptSecret(key, sealed)
	if err != nil {
		return side, "secret unreadable"
	}
	raw, _ := base64.StdEncoding.DecodeString(strings.TrimPrefix(secret, "whsec_"))
	mac := hmac.New(sha256.New, raw)
	mac.Write([]byte(eventID + "." + timestamp + "." + body))
	if signature == "v1,"+base64.StdEncoding.EncodeToString(mac.Sum(nil)) {
		return side, "valid"
	}
	return side, "invalid"
}

var sideDir = regexp.MustCompile(`/diffh-[^/]+/([ab])/orbit\.sqlite$`)

func findSecret(query string) (string, []byte) {
	files, _ := filepath.Glob("/tmp/diffh-*/*/orbit.sqlite")
	for _, file := range files {
		match := sideDir.FindStringSubmatch(file)
		// Only the running replays: old work folders of other runs would make each lookup slow.
		if info, err := os.Stat(file); match == nil || err != nil || time.Since(info.ModTime()) > 15*time.Minute {
			continue
		}
		out, err := exec.Command("sqlite3", "-readonly", file, strings.Replace(query, "SELECT s.signing_secret",
			"SELECT hex(s.signing_secret)", 1)).Output()
		if text := strings.TrimSpace(string(out)); err == nil && text != "" {
			sealed, _ := hex.DecodeString(strings.SplitN(text, "\n", 2)[0])
			return match[1], sealed
		}
	}
	admin, err := sql.Open("pgx", pgServer+"orbit")
	if err != nil {
		return "?", nil
	}
	defer admin.Close()
	rows, err := admin.Query("SELECT datname FROM pg_database WHERE datname LIKE 'diffh\\_%'")
	if err != nil {
		return "?", nil
	}
	var names []string
	for rows.Next() {
		var name string
		_ = rows.Scan(&name)
		names = append(names, name)
	}
	rows.Close()
	for _, name := range names {
		database, err := sql.Open("pgx", pgServer+name)
		if err != nil {
			continue
		}
		var sealed []byte
		err = database.QueryRow(query).Scan(&sealed)
		database.Close()
		if err == nil {
			return name[len("diffh_") : len("diffh_")+1], sealed
		}
	}
	return "?", nil
}

var (
	uuidPattern = regexp.MustCompile(`[0-9a-f]{8}-[0-9a-f]{4}-[0-9a-f]{4}-[0-9a-f]{4}-[0-9a-f]{12}`)
	timePattern = regexp.MustCompile(`\d{4}-\d\d-\d\dT\d\d:\d\d:\d\d(\.\d+)?Z`)
	// version is the task revision, a hash of version and updated_at: random per side.
	versionPattern = regexp.MustCompile(`"version":\d+`)
)

func check(logPath string) int {
	file, err := os.Open(logPath)
	if err != nil {
		log.Fatal(err)
	}
	defer file.Close()
	bySide := map[string][]record{}
	scanner := bufio.NewScanner(file)
	scanner.Buffer(make([]byte, 1<<20), 1<<24)
	for scanner.Scan() {
		var rec record
		if err := json.Unmarshal(scanner.Bytes(), &rec); err != nil {
			log.Fatal(err)
		}
		bySide[rec.Side] = append(bySide[rec.Side], rec)
	}
	problems := 0
	report := func(format string, args ...any) {
		problems++
		fmt.Printf("DIFF "+format+"\n", args...)
	}
	if n := len(bySide["?"]); n > 0 {
		report("%d requests of no known side (first: %s %s)", n, bySide["?"][0].Path, bySide["?"][0].Signature)
	}
	keyed := map[string]map[string]record{}
	for _, side := range []string{"a", "b"} {
		keyed[side] = map[string]record{}
		seen := map[string]int{}
		for _, rec := range bySide[side] {
			if rec.Signature != "valid" {
				report("side %s %s: signature %s", side, rec.Path, rec.Signature)
			}
			now := time.Now().Unix()
			if ts, err := strconv.ParseInt(rec.Header["webhook-timestamp"][0], 10, 64); err != nil || ts < now-3600 || ts > now+60 ||
				ts > rec.ReceivedAt/1000+1 || ts < rec.ReceivedAt/1000-11 {
				report("side %s %s: webhook-timestamp %v", side, rec.Path, rec.Header["webhook-timestamp"])
			}
			k := key(rec)
			seen[k]++
			keyed[side][fmt.Sprintf("%s #%d", k, seen[k])] = rec
		}
	}
	keys := map[string]bool{}
	for _, side := range []string{"a", "b"} {
		for k := range keyed[side] {
			keys[k] = true
		}
	}
	sorted := make([]string, 0, len(keys))
	for k := range keys {
		sorted = append(sorted, k)
	}
	sort.Strings(sorted)
	masks := map[string]map[string]string{"a": {}, "b": {}}
	mask := func(side, text string) string {
		text = uuidPattern.ReplaceAllStringFunc(text, func(id string) string {
			if _, ok := masks[side][id]; !ok {
				masks[side][id] = fmt.Sprintf("<id:%d>", len(masks[side])+1)
			}
			return masks[side][id]
		})
		return versionPattern.ReplaceAllString(timePattern.ReplaceAllString(text, "<time>"), `"version":<rev>`)
	}
	for _, k := range sorted {
		a, inA := keyed["a"][k]
		b, inB := keyed["b"][k]
		if !inA || !inB {
			report("%s: only in %s", k, map[bool]string{true: "A", false: "B"}[inA])
			continue
		}
		if ma, mb := mask("a", a.Body), mask("b", b.Body); ma != mb {
			report("%s: body\n  A=%s\n  B=%s", k, ma, mb)
		}
		names := map[string]bool{}
		for name := range a.Header {
			names[name] = true
		}
		for name := range b.Header {
			names[name] = true
		}
		for name := range names {
			va, vb := strings.Join(a.Header[name], ","), strings.Join(b.Header[name], ",")
			switch name {
			case "content-length":
				// The task revision in the body has a varying number of digits: check each side against its body.
				if va != strconv.Itoa(len(a.Body)) || vb != strconv.Itoa(len(b.Body)) {
					report("%s: content-length A=%q (body %d) B=%q (body %d)", k, va, len(a.Body), vb, len(b.Body))
				}
			case "webhook-timestamp", "webhook-signature":
				if (va == "") != (vb == "") {
					report("%s: header %s A=%q B=%q", k, name, va, vb)
				}
			default:
				if mask("a", va) != mask("b", vb) {
					report("%s: header %s A=%q B=%q", k, name, va, vb)
				}
			}
		}
		if a.Method != b.Method {
			report("%s: method A=%s B=%s", k, a.Method, b.Method)
		}
	}
	fmt.Printf("== deliveries: A %d, B %d, pairs %d, differences %d\n", len(bySide["a"]), len(bySide["b"]), len(sorted), problems)
	if problems > 0 {
		return 1
	}
	return 0
}

// key names a request by what is the same on both sides: the path, the action, and the task (its identifier,
// or the task id masked out for a moved-out event).
func key(rec record) string {
	var body struct {
		Origin struct {
			Action string `json:"action"`
		} `json:"origin"`
		Data struct {
			MovedOut bool `json:"moved_out"`
			Task     struct {
				Identifier string `json:"identifier"`
			} `json:"task"`
			Changes map[string]any `json:"changes"`
		} `json:"data"`
	}
	_ = json.Unmarshal([]byte(rec.Body), &body)
	changes := make([]string, 0, len(body.Data.Changes))
	for name := range body.Data.Changes {
		changes = append(changes, name)
	}
	sort.Strings(changes)
	return fmt.Sprintf("%s %s %s moved_out=%v changes=%s", rec.Path, body.Origin.Action, body.Data.Task.Identifier,
		body.Data.MovedOut, strings.Join(changes, "+"))
}
