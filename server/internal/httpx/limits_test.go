package httpx

import (
	"net/http"
	"net/http/httptest"
	"testing"
)

func TestLongRunningAndStreamingRequestsHaveNoRequestTimeout(t *testing.T) {
	limits := DefaultLimits()
	request := func(method, path, header, value string) (*http.Request, string) {
		r := httptest.NewRequest(method, path, nil)
		if header != "" {
			r.Header.Set(header, value)
		}
		return r, path
	}
	for _, timed := range []struct{ method, path, header, value string }{
		{"GET", "/api/v1/workspaces/w/tasks", "", ""},
		{"POST", "/api/v1/workspaces/w/tasks", "Content-Type", "application/json"},
		// Only the Drive folder ZIP route streams without a timeout.
		{"POST", "/api/v1/workspaces/w/drive/items/i/zip", "", ""},
		{"GET", "/api/v1/workspaces/w/anything/zip", "", ""},
		{"GET", "/api/v1/workspaces/w/drive/items/i/x/zip", "", ""},
		{"GET", "/api/v1/workspaces//drive/items/i/zip", "", ""},
	} {
		r, path := request(timed.method, timed.path, timed.header, timed.value)
		if limits.requestTimeout(r, path) == 0 {
			t.Errorf("%s %s has no timeout", timed.method, timed.path)
		}
	}
	for _, long := range []struct{ method, path, header, value string }{
		{"GET", "/api/v1/workspaces/w/live", "Upgrade", "websocket"},
		{"POST", "/api/v1/workspaces/w/chat/files", "Content-Type", "multipart/form-data; boundary=x"},
		{"POST", "/api/v1/admin/backups", "", ""},
		{"GET", "/api/v1/workspaces/w/exports/e/download", "", ""},
		{"GET", "/api/v1/workspaces/w/drive/items/i/download", "", ""},
		{"GET", "/api/v1/workspaces/w/drive/items/i/zip", "", ""},
		{"GET", "/api/v1/workspaces/w/pages/p/export", "", ""},
	} {
		r, path := request(long.method, long.path, long.header, long.value)
		if limits.requestTimeout(r, path) != 0 {
			t.Errorf("%s %s has a timeout", long.method, long.path)
		}
	}
}

const (
	tusPath = "/api/v1/workspaces/x/drive/uploads/y"
	tusType = "application/offset+octet-stream"
	mib     = 1024 * 1024
)

func tusLimits() Limits {
	limits := DefaultLimits()
	limits.MaxBodyBytes = 100 * mib
	limits.RawUpload = &RawUpload{PathMarker: "/drive/uploads/", MaxBytes: 64 * mib}
	return limits
}

func tusRequest(path, contentType string, length int64) *http.Request {
	r := httptest.NewRequest("PATCH", path, nil)
	r.Header.Set("Content-Type", contentType)
	r.ContentLength = length
	return r
}

func TestTusPatchMayUseTheRawUploadLimit(t *testing.T) {
	limits := tusLimits()
	if limits.requestIsTooLarge(tusRequest(tusPath, tusType, 40*mib), tusPath) {
		t.Error("a 40 MiB chunk is too large")
	}
	if !limits.requestIsTooLarge(tusRequest(tusPath, tusType, 64*mib+1), tusPath) {
		t.Error("a chunk over 64 MiB fits")
	}
	// The raw limit needs the path marker and the content type.
	other := "/api/v1/workspaces/x/other/y"
	if !limits.requestIsTooLarge(tusRequest(other, tusType, 40*mib), other) {
		t.Error("the raw limit applies to another path")
	}
	if !limits.requestIsTooLarge(tusRequest(tusPath, "application/json", 40*mib), tusPath) {
		t.Error("the raw limit applies to JSON")
	}
	// Without the setting, a chunk has the normal limit.
	if !DefaultLimits().requestIsTooLarge(tusRequest(tusPath, tusType, 40*mib), tusPath) {
		t.Error("the raw limit applies without the setting")
	}
}

func TestTusPatchHasNoRequestTimeout(t *testing.T) {
	limits := tusLimits()
	if limits.requestTimeout(tusRequest(tusPath, tusType, 10), tusPath) != 0 {
		t.Error("a chunk has a timeout")
	}
	if limits.requestTimeout(tusRequest(tusPath, " Application/Offset+Octet-Stream", 10), tusPath) != 0 {
		t.Error("a chunk with a differently written type has a timeout")
	}
	if limits.requestTimeout(tusRequest(tusPath, "application/json", 10), tusPath) == 0 {
		t.Error("JSON to the upload path has no timeout")
	}
	other := "/api/v1/workspaces/x/other/y"
	if limits.requestTimeout(tusRequest(other, tusType, 10), other) == 0 {
		t.Error("a raw body to another path has no timeout")
	}
}
