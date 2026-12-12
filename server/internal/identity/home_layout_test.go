package identity

import (
	"net/http"
	"testing"

	"github.com/coollabsio/orbit/server/internal/platform/db"
)

// Home starts with the default layout, keeps what the user saves, and refuses a layout outside the bounds
// without changing the saved one.
func TestHomeLayout(t *testing.T) {
	eachBackend(t, func(t *testing.T, database *db.Database) {
		passwordUser(t, database, "ada@example.com")
		b := &browser{t: t, router: server(database)}
		b.call("POST", "/api/v1/auth/login", login)

		status, body, _ := b.call("GET", "/api/v1/auth/home-layout", "")
		if status != http.StatusOK || jsonText(body) != `{"columns":2,"sections":[],"start_page":"home"}` {
			t.Fatalf("default: %d %v", status, body)
		}

		// keys in sorted order, as jsonText writes the decoded answer
		saved := `{"columns":1,"sections":[{"hidden":false,"id":"docs"},{"hidden":true,"id":"overdue"}],"start_page":"chat"}`
		if status, body, _ := b.call("PUT", "/api/v1/auth/home-layout", saved); status != http.StatusOK {
			t.Fatalf("save: %d %v", status, body)
		}
		for _, refused := range []string{
			`{"columns":3,"sections":[]}`,
			`{"columns":2,"sections":[{"id":"docs","hidden":false},{"id":"docs","hidden":true}]}`,
			`{"columns":2,"sections":[{"id":"Docs!","hidden":false}]}`,
			`{"columns":2,"sections":[],"start_page":""}`,
			`{"columns":2,"sections":[{"id":"docs"}]}`,
			`{"columns":2,"sections":[{"id":"docs","hidden":null}]}`,
		} {
			if status, body, _ := b.call("PUT", "/api/v1/auth/home-layout", refused); status != http.StatusUnprocessableEntity {
				t.Fatalf("%s: %d %v", refused, status, body)
			}
		}
		status, body, _ = b.call("GET", "/api/v1/auth/home-layout", "")
		if status != http.StatusOK || jsonText(body) != saved {
			t.Fatalf("saved: %d %v", status, body)
		}
		// a client that does not send the start page saves Home
		b.call("PUT", "/api/v1/auth/home-layout", `{"columns":2,"sections":[]}`)
		if _, body, _ = b.call("GET", "/api/v1/auth/home-layout", ""); body["start_page"] != "home" {
			t.Fatalf("no start page: %v", body)
		}
	})
}
