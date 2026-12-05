// Package trellofake is a stateful fake of Trello's REST API and file host, with the fixtures of
// the import API tests. The Trello tests run against it, and the importmock tool serves it for live checks.
package trellofake

import (
	"encoding/json"
	"fmt"
	"net/http"
	"strings"
	"sync"
)

func New(base string) *Fake { return &Fake{Base: base, hits: map[string]int{}} }

// UploadAuth is the Authorization header of each download of the card file.
func (f *Fake) UploadAuth() []string {
	f.mu.Lock()
	defer f.mu.Unlock()
	return append([]string(nil), f.uploadAuth...)
}

func writeJSON(w http.ResponseWriter, v any) {
	w.Header().Set("Content-Type", "application/json")
	json.NewEncoder(w).Encode(v)
}

func plain(w http.ResponseWriter, status int, text string) {
	w.WriteHeader(status)
	w.Write([]byte(text))
}

const (
	Key      = "trellokey1"
	Token    = "trellotoken1"
	Website  = "b1b1b1b1b1b1b1b1b1b1b1b1"
	Personal = "b2b2b2b2b2b2b2b2b2b2b2b2"
	OldBoard = "b3b3b3b3b3b3b3b3b3b3b3b3"
)

var PNG = []byte("\x89\x50\x4e\x47\x0d\x0a\x1a\x0a\x00\x00\x00\x0d\x49\x48\x44\x52\x00\x00\x00\x01\x00\x00\x00\x01\x08" +
	"\x04\x00\x00\x00\xb5\x1c\x0c\x02\x00\x00\x00\x0b\x49\x44\x41\x54\x78\xda\x63\x64\xf8\x0f\x00\x01\x05\x01\x01\x27" +
	"\x18\xe3\x66\x00\x00\x00\x00\x49\x45\x4e\x44\xae\x42\x60\x82")

var Authorization = fmt.Sprintf(`OAuth oauth_consumer_key="%s", oauth_token="%s"`, Key, Token)

type Fake struct {
	// Base is the fake's URL; attachments link under it.
	Base       string
	mu         sync.Mutex
	hits       map[string]int
	uploadAuth []string
}

func (f *Fake) Hits(name string) int {
	f.mu.Lock()
	defer f.mu.Unlock()
	return f.hits[name]
}

func (f *Fake) UploadURL() string {
	return f.Base + "/1/cards/c1/attachments/a1/download/shot.png"
}

type object = map[string]any

func card(cardID, name, list string, pos float64) object {
	return object{"id": cardID, "name": name, "desc": "", "closed": false, "idList": list, "idLabels": []any{},
		"idMembers": []any{}, "start": nil, "due": nil, "dueComplete": false, "pos": pos,
		"url": "https://trello.com/c/" + cardID + "/card", "shortUrl": "https://trello.com/c/" + cardID,
		"dateLastActivity": "1970-01-01T00:01:40.000Z", "attachments": []any{}, "customFieldItems": []any{}}
}

func websiteCards(upload string) []any {
	design := card("c1", "Design homepage", "l-doing", 1)
	design["desc"] = "Make it **pop**\n\n![shot.png](" + upload + ")"
	design["idLabels"] = []any{"lb1", "lb2", "lb3"}
	design["idMembers"] = []any{"m1", "m2", "m3"}
	design["start"] = "1970-01-02T00:00:00.000Z"
	design["due"] = "1970-01-11T00:00:00.000Z"
	design["dueComplete"] = true
	design["attachments"] = []any{
		object{"id": "a1", "name": "shot.png", "url": upload, "isUpload": true, "bytes": len(PNG)},
		object{"id": "a2", "name": "PR #12", "url": "https://github.com/acme/web/pull/12", "isUpload": false},
	}
	design["customFieldItems"] = []any{object{"idCustomField": "f1", "value": object{"text": "3d"}}}

	ship := card("c2", "Ship it", "l-shipped", 1)
	ship["idMembers"] = []any{"m1"}
	ship["due"] = "1970-01-11T00:00:00.000Z"
	ship["dueComplete"] = true
	return []any{design, ship, card("c3", "Old idea", "l-old", 1), card("c4", "Brainstorm", "l-ideas", 1)}
}

func comment(commentID, cardID, author, date, text string) object {
	return object{"id": commentID, "date": date, "data": object{"text": text, "card": object{"id": cardID}},
		"memberCreator": object{"id": "mc-" + commentID, "fullName": author, "username": "x"}}
}

func (f *Fake) ServeHTTP(w http.ResponseWriter, r *http.Request) {
	auth := r.Header.Get("Authorization")
	path := r.URL.Path
	filter := r.URL.Query().Get("filter")
	name := path
	if strings.HasSuffix(path, "/lists") {
		name = path + "?filter=" + filter
	}
	f.mu.Lock()
	f.hits[name]++
	f.mu.Unlock()
	if path == "/1/cards/c1/attachments/a1/download/shot.png" {
		f.mu.Lock()
		f.uploadAuth = append(f.uploadAuth, auth)
		f.mu.Unlock()
		if auth != Authorization {
			w.WriteHeader(http.StatusUnauthorized)
			return
		}
		w.Header().Set("Content-Type", "image/png")
		w.Write(PNG)
		return
	}
	if auth != Authorization {
		message := "invalid key"
		if strings.Contains(auth, `oauth_consumer_key="`+Key+`"`) {
			message = "invalid token"
		}
		plain(w, http.StatusUnauthorized, message)
		return
	}
	rest, ok := strings.CutPrefix(path, "/1/")
	if !ok {
		w.WriteHeader(http.StatusNotFound)
		return
	}
	board, resource := "", rest
	if after, ok := strings.CutPrefix(rest, "boards/"); ok {
		board, resource, _ = strings.Cut(after, "/")
	}
	var body any
	switch {
	case board == "" && resource == "members/me":
		body = object{"id": "m0", "fullName": "Ada Trello", "username": "ada"}
	case board == "" && resource == "members/me/organizations":
		body = []any{object{"id": "o1", "displayName": "Acme", "name": "acme"}}
	case board == "" && resource == "members/me/boards":
		body = []any{
			object{"id": Website, "name": "Website Launch", "closed": false, "idOrganization": "o1"},
			object{"id": Personal, "name": "Personal", "closed": false, "idOrganization": nil},
			object{"id": OldBoard, "name": "Old Board", "closed": true, "idOrganization": "o1"},
		}
	case board == OldBoard:
		plain(w, http.StatusForbidden, "unauthorized permission requested")
		return
	case board == Website && resource == "lists" && filter == "open":
		body = []any{object{"id": "l-ideas", "cards": []any{object{"id": "c4"}}},
			object{"id": "l-doing", "cards": []any{object{"id": "c1"}}},
			object{"id": "l-shipped", "cards": []any{object{"id": "c2"}}}}
	case board == Website && resource == "lists" && filter == "all":
		body = []any{
			object{"id": "l-doing", "name": "Doing", "closed": false, "pos": 2},
			object{"id": "l-old", "name": "Old", "closed": true, "pos": 4},
			object{"id": "l-ideas", "name": "Ideas", "closed": false, "pos": "1"},
			object{"id": "l-shipped", "name": "Shipped", "closed": false, "pos": 3},
		}
	case board == Website && resource == "labels":
		body = []any{object{"id": "lb1", "name": "Bug", "color": "red_dark"},
			object{"id": "lb2", "name": "", "color": "green"}, object{"id": "lb3", "name": "", "color": nil}}
	case board == Website && resource == "members":
		body = []any{object{"id": "m1", "fullName": "Member", "username": "member"},
			object{"id": "m2", "fullName": "Sam Twin", "username": "sam"},
			object{"id": "m3", "fullName": nil, "username": "ghost"}}
	case board == Website && resource == "customFields":
		body = []any{object{"id": "f1", "name": "Estimate", "type": "text", "options": nil}}
	case board == Website && resource == "cards/open":
		body = websiteCards(f.UploadURL())
	case board == Website && resource == "cards/closed":
		body = []any{object{"id": "x1"}, object{"id": "x2"}}
	case board == Website && resource == "checklists":
		body = []any{object{"id": "k1", "name": "Launch", "idCard": "c1", "pos": 1, "checkItems": []any{
			object{"name": "Ship it", "state": "incomplete", "pos": 2},
			object{"name": "Write post", "state": "complete", "pos": 1},
		}}}
	case board == Website && resource == "actions":
		// Newest first, as Trello lists actions.
		body = []any{
			comment("a3", "c3", "Grace Hopper", "2024-05-02T08:00:00.000Z", "on an archived list"),
			comment("a2", "c1", "Grace Hopper", "2024-05-01T10:00:00.000Z", "Thanks!"),
			comment("a1", "c1", "Ada Lovelace", "2024-05-01T09:30:00.000Z", "Looks **great**"),
		}
	case board == Personal && resource == "lists" && filter == "open":
		body = []any{object{"id": "l-todo", "cards": []any{object{"id": "c5"}}}}
	case board == Personal && resource == "lists" && filter == "all":
		body = []any{object{"id": "l-todo", "name": "Todo", "closed": false, "pos": 1}}
	case board == Personal && resource == "members":
		body = []any{object{"id": "m1", "fullName": "Member"}}
	case board == Personal && resource == "customFields":
		plain(w, http.StatusForbidden, "Power-Up disabled")
		return
	case board == Personal && resource == "cards/open":
		body = []any{card("c5", "Buy milk", "l-todo", 1)}
	case board == Personal && (resource == "labels" || resource == "cards/closed" || resource == "checklists" ||
		resource == "actions"):
		body = []any{}
	default:
		plain(w, http.StatusNotFound, "model not found")
		return
	}
	writeJSON(w, body)
}
