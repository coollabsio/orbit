package admin

import (
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"

	"github.com/coollabsio/orbit/server/internal/httpx"
	"github.com/coollabsio/orbit/server/internal/platform/db"
	"github.com/coollabsio/orbit/server/internal/session"
	"github.com/coollabsio/orbit/server/internal/testdb"
)

func TestLimitsRoundtripDriveMaxFileBytes(t *testing.T) {
	testdb.EachBackend(t, func(t *testing.T, database *db.Database) {
		a := setup(t, database)
		router := httpx.NewRouter()
		Register(router, database, Options{Auth: session.NewAuthenticator(database, session.SecureCookies()),
			PublicOrigin: "https://orbit.test"})
		token := testdb.Session(t, database, a.root)
		save := func(body string) (int, map[string]any) {
			t.Helper()
			request := httptest.NewRequest("PUT", "/api/v1/admin/settings/limits", strings.NewReader(body))
			request.Header.Set("Content-Type", "application/json")
			request.Header.Set("Authorization", "Bearer "+token)
			response := httptest.NewRecorder()
			router.ServeHTTP(response, request)
			var decoded map[string]any
			if err := json.Unmarshal(response.Body.Bytes(), &decoded); err != nil {
				t.Fatalf("%s: %v", response.Body, err)
			}
			return response.Code, decoded
		}
		stored := func() int64 {
			return scalar(t, database, "SELECT drive_max_file_bytes FROM instance_settings WHERE id = 1")
		}
		if stored() != 5_000_000_000 {
			t.Fatal(stored())
		}

		status, body := save(`{"drive_max_file_bytes": 2500000000}`)
		limits, _ := body["limits"].(map[string]any)
		if status != http.StatusOK || limits["drive_max_file_bytes"] != float64(2_500_000_000) || stored() != 2_500_000_000 {
			t.Fatal(status, body)
		}
		var metadata string
		if err := database.Pool().QueryRow("SELECT metadata_json FROM audit_events WHERE action = 'instance.limits_updated' " +
			"ORDER BY occurred_at DESC, id DESC LIMIT 1").Scan(&metadata); err != nil ||
			!strings.Contains(metadata, `"drive_max_file_bytes":2500000000`) {
			t.Fatal(metadata, err)
		}

		// A save that leaves the field out keeps it.
		if status, body := save(`{"max_owned_workspaces": 4}`); status != http.StatusOK || stored() != 2_500_000_000 {
			t.Fatal(status, body)
		}
		// The bounds are 1 MiB and 5 TB, both allowed.
		for _, value := range []string{"1048576", "5000000000000"} {
			if status, body := save(`{"drive_max_file_bytes": ` + value + `}`); status != http.StatusOK {
				t.Fatal(value, status, body)
			}
		}
		for _, value := range []string{"0", "1048575", "5000000000001"} {
			status, body := save(`{"drive_max_file_bytes": ` + value + `}`)
			if status != http.StatusUnprocessableEntity || body["code"] != "invalid_limits" ||
				body["detail"] != "The Drive file size limit must be between 1048576 bytes (1 MiB) and "+
					"5000000000000 bytes (5 TB)." {
				t.Fatal(value, status, body)
			}
		}
		if stored() != 5_000_000_000_000 {
			t.Fatal(stored())
		}
	})
}
