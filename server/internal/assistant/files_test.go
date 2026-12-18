package assistant

import (
	"bytes"
	"encoding/base64"
	"encoding/json"
	"mime/multipart"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"
	"time"

	"github.com/coollabsio/orbit/server/internal/assistant/model"
	"github.com/coollabsio/orbit/server/internal/assistant/wire"
	"github.com/coollabsio/orbit/server/internal/mcp"
	"github.com/coollabsio/orbit/server/internal/platform/db"
	"github.com/coollabsio/orbit/server/internal/platform/files"
	"github.com/coollabsio/orbit/server/internal/session"
	"github.com/coollabsio/orbit/server/internal/testdb"
	"github.com/coollabsio/orbit/server/internal/tokenapi"
)

// A 1×1 PNG.
var onePixel, _ = base64.StdEncoding.DecodeString("iVBORw0KGgoAAAANSUhEUgAAAAEAAAABCAYAAAAfFcSJAAAADUlEQVR42mNk+M9QDwADhgGAWjR9awAAAABJRU5ErkJggg==")

type fileHarness struct {
	*harness
	files   *Files
	uploads *files.UploadService
	router  http.Handler
}

// newFileHarness is a harness whose runner and tools store files in a temporary blob store.
func newFileHarness(t *testing.T, database *db.Database, steps ...model.FakeStep) *fileHarness {
	t.Helper()
	uploads := files.NewUploadService(database, files.NewLocalBlobStore(t.TempDir()), files.NewAttachmentMutationCoordinator(),
		files.DefaultUploadLimits())
	box := mcp.NewTools(mcp.NewCalls(tokenapi.New(database, "http://orbit.test").WithUploads(uploads))).Toolbox()
	h := newHarnessWith(t, database, box, 0, steps...)
	fs := NewFiles(database, uploads, h.runner.settings)
	h.runner.WithFiles(fs)
	router := routes(database, h.runner)
	RegisterFiles(router, session.NewAuthenticator(database, session.SecureCookies()), fs)
	return &fileHarness{harness: h, files: fs, uploads: uploads, router: router}
}

func (h *fileHarness) filesPath(suffix string) string {
	return "/api/v1/workspaces/" + h.f.ws.String() + "/assistant/files" + suffix
}

// upload posts one multipart file as the member with bearer.
func (h *fileHarness) upload(bearer, name string, data []byte) *httptest.ResponseRecorder {
	h.t.Helper()
	var body bytes.Buffer
	form := multipart.NewWriter(&body)
	part, err := form.CreateFormFile("file", name)
	if err != nil {
		h.t.Fatal(err)
	}
	part.Write(data)
	form.Close()
	request := httptest.NewRequest("POST", h.filesPath(""), &body)
	request.Header.Set("Content-Type", form.FormDataContentType())
	request.Header.Set("Authorization", "Bearer "+bearer)
	response := httptest.NewRecorder()
	h.router.ServeHTTP(response, request)
	return response
}

// uploaded uploads a file that must be accepted and returns it.
func (h *fileHarness) uploaded(bearer, name string, data []byte) FileView {
	h.t.Helper()
	response := h.upload(bearer, name, data)
	if response.Code != http.StatusCreated {
		h.t.Fatalf("upload %s: %d %s", name, response.Code, response.Body)
	}
	var file FileView
	if err := json.Unmarshal(response.Body.Bytes(), &file); err != nil {
		h.t.Fatal(err)
	}
	return file
}

func filePart(file FileView) wire.Part {
	name := file.Name
	return wire.FilePart{MediaType: file.MediaType, URL: file.URL, Filename: &name}
}

func TestUploadedFileIsTheOwnersOnly(t *testing.T) {
	testdb.EachBackend(t, func(t *testing.T, database *db.Database) {
		h := newFileHarness(t, database)
		owner, member := testdb.Session(t, database, h.f.owner), testdb.Session(t, database, h.f.member)
		file := h.uploaded(owner, "photo.png", onePixel)
		if file.MediaType != "image/png" || file.Size != int64(len(onePixel)) || file.Name != "photo.png" ||
			file.URL != h.filesPath("/"+file.ID.String()) {
			t.Fatalf("file = %+v", file)
		}
		if response := send(t, h.router, owner, "GET", file.URL, ""); response.Code != http.StatusOK ||
			!bytes.Equal(response.Body.Bytes(), onePixel) {
			t.Fatalf("owner download: %d", response.Code)
		}
		if response := send(t, h.router, member, "GET", file.URL, ""); response.Code != http.StatusNotFound {
			t.Fatalf("another member's download: %d", response.Code)
		}
	})
}

func TestUploadRefusesOtherTypesAndLargeFiles(t *testing.T) {
	testdb.EachBackend(t, func(t *testing.T, database *db.Database) {
		h := newFileHarness(t, database)
		owner := testdb.Session(t, database, h.f.owner)
		zip := append([]byte("PK\x03\x04"), bytes.Repeat([]byte{0}, 40)...)
		if response := h.upload(owner, "archive.zip", zip); response.Code != http.StatusUnsupportedMediaType ||
			problemCode(t, response) != "assistant_file_type" {
			t.Fatalf("zip: %d %s", response.Code, response.Body)
		}
		limit := int64(100)
		if _, err := h.runner.settings.SaveInstance(h.ctx, InstanceInput{UploadLimitBytes: &limit,
			Model: ModelInput{Provider: "anthropic", Model: "claude-x"}}); err != nil {
			t.Fatal(err)
		}
		if response := h.upload(owner, "notes.txt", bytes.Repeat([]byte("a"), 101)); response.Code !=
			http.StatusRequestEntityTooLarge || problemCode(t, response) != "upload_too_large" {
			t.Fatalf("over the limit: %d %s", response.Code, response.Body)
		}
	})
}

// lastUserParts is the parts of the last user message of the first model request.
func lastUserParts(t *testing.T, h *harness) []wire.Part {
	t.Helper()
	requests := h.stepRequests()
	if len(requests) == 0 {
		t.Fatal("no model request")
	}
	messages := requests[len(requests)-1].Messages
	for i := len(messages) - 1; i >= 0; i-- {
		if messages[i].Role == wire.RoleUser {
			return messages[i].Parts
		}
	}
	t.Fatal("no user message")
	return nil
}

func TestFilesReachTheModelAsItCanReadThem(t *testing.T) {
	testdb.EachBackend(t, func(t *testing.T, database *db.Database) {
		h := newFileHarness(t, database, model.FakeStep{Text: "Seen."}, model.FakeStep{Text: "Seen."})
		owner := testdb.Session(t, database, h.f.owner)
		image := h.uploaded(owner, "photo.png", onePixel)
		notes := h.uploaded(owner, "notes.md", []byte("# Plan\nShip on Friday"))
		setCapabilities := func(images bool) {
			raw, _ := json.Marshal(model.Capabilities{Tools: true, Images: images})
			if _, err := database.Pool().ExecContext(h.ctx, "UPDATE assistant_instance_settings SET capabilities = $1",
				string(raw)); err != nil {
				t.Fatal(err)
			}
		}
		message := wire.Message{Role: wire.RoleUser, Parts: []wire.Part{wire.TextPart{Text: "Look"}, filePart(image),
			filePart(notes)}}

		setCapabilities(true)
		if _, err := h.runner.Start(h.ctx, StartInput{WorkspaceID: h.f.ws, UserID: h.f.owner, ConversationID: h.conv,
			Message: message}); err != nil {
			t.Fatal(err)
		}
		h.runner.Wait()
		var sawImage, sawNotes bool
		for _, part := range lastUserParts(t, h.harness) {
			switch p := part.(type) {
			case wire.FilePart:
				sawImage = sawImage || strings.HasPrefix(p.URL, "data:image/png;base64,")
			case wire.TextPart:
				sawNotes = sawNotes || (strings.Contains(p.Text, "notes.md") && strings.Contains(p.Text, "Ship on Friday"))
			}
		}
		if !sawImage || !sawNotes {
			t.Fatalf("with images: %#v", lastUserParts(t, h.harness))
		}

		setCapabilities(false)
		h.newConversation()
		if _, err := h.runner.Start(h.ctx, StartInput{WorkspaceID: h.f.ws, UserID: h.f.owner, ConversationID: h.conv,
			Message: message}); err == nil {
			t.Fatal("a file sent in another conversation was accepted")
		}
		again := h.uploaded(owner, "photo.png", onePixel)
		if _, err := h.runner.Start(h.ctx, StartInput{WorkspaceID: h.f.ws, UserID: h.f.owner, ConversationID: h.conv,
			Message: wire.Message{Role: wire.RoleUser, Parts: []wire.Part{filePart(again)}}}); err != nil {
			t.Fatal(err)
		}
		h.runner.Wait()
		parts := lastUserParts(t, h.harness)
		if len(parts) != 1 {
			t.Fatalf("without images: %#v", parts)
		}
		if text, ok := parts[0].(wire.TextPart); !ok || !strings.Contains(text.Text, "photo.png") {
			t.Fatalf("without images the model reads a note: %#v", parts)
		}
	})
}

func TestMessageFilesAreTheMembersAndAtMostFive(t *testing.T) {
	testdb.EachBackend(t, func(t *testing.T, database *db.Database) {
		h := newFileHarness(t, database)
		owner, member := testdb.Session(t, database, h.f.owner), testdb.Session(t, database, h.f.member)
		theirs := h.uploaded(member, "theirs.txt", []byte("private"))
		message := wire.Message{Role: wire.RoleUser, Parts: []wire.Part{wire.TextPart{Text: "Read"}, filePart(theirs)}}
		if response := send(t, h.router, owner, "POST", h.path("/messages"), messageBody(t, message)); response.Code !=
			http.StatusUnprocessableEntity || problemCode(t, response) != "assistant_message_invalid" {
			t.Fatalf("another member's file: %d %s", response.Code, response.Body)
		}
		six := wire.Message{Role: wire.RoleUser}
		for range 6 {
			six.Parts = append(six.Parts, filePart(h.uploaded(owner, "a.txt", []byte("a"))))
		}
		if response := send(t, h.router, owner, "POST", h.path("/messages"), messageBody(t, six)); response.Code !=
			http.StatusUnprocessableEntity || !strings.Contains(response.Body.String(), "5 files") {
			t.Fatalf("six files: %d %s", response.Code, response.Body)
		}
	})
}

func TestAttachFileAttachesItToATask(t *testing.T) {
	testdb.EachBackend(t, func(t *testing.T, database *db.Database) {
		h := newFileHarness(t, database)
		owner := testdb.Session(t, database, h.f.owner)
		file := h.uploaded(owner, "photo.png", onePixel)
		taskID, _ := h.task("Fix the logo")
		p := principalOf(t, h.store, h.f.ws, h.f.owner)
		attached := callTool(t, h.box, p, ToolAttachFile, map[string]any{"file_id": file.ID.String(), "task_id": taskID})
		if attached["file_name"] != "photo.png" {
			t.Fatalf("attached = %v", attached)
		}
		list := callTool(t, h.box, p, "list_task_attachments", map[string]any{"task_id": taskID})
		if items, _ := list["items"].([]any); len(items) != 1 {
			t.Fatalf("attachments = %v", list)
		}
		member := principalOf(t, h.store, h.f.ws, h.f.member)
		raw, _ := json.Marshal(map[string]any{"file_id": file.ID.String(), "task_id": taskID})
		if _, isError, err := h.box.Call(h.ctx, member, ToolAttachFile, raw); err != nil || !isError {
			t.Fatalf("another member attached the owner's file: %v %v", isError, err)
		}
	})
}

func TestSentFilesStayAndUnsentFilesGoAfterADay(t *testing.T) {
	testdb.EachBackend(t, func(t *testing.T, database *db.Database) {
		h := newFileHarness(t, database, model.FakeStep{Text: "Seen."})
		owner := testdb.Session(t, database, h.f.owner)
		sent, unsent := h.uploaded(owner, "sent.txt", []byte("kept")), h.uploaded(owner, "unsent.txt", []byte("dropped"))
		if _, err := h.runner.Start(h.ctx, StartInput{WorkspaceID: h.f.ws, UserID: h.f.owner, ConversationID: h.conv,
			Message: wire.Message{Role: wire.RoleUser, Parts: []wire.Part{filePart(sent)}}}); err != nil {
			t.Fatal(err)
		}
		h.runner.Wait()
		later := time.Now().Add(3 * 24 * time.Hour)
		if purged, err := h.files.PurgeUnsent(h.ctx, later); err != nil || purged != 1 {
			t.Fatalf("purged %d, %v", purged, err)
		}
		if _, err := h.uploads.Reconcile(h.ctx, later.UnixMilli()); err != nil {
			t.Fatal(err)
		}
		if response := send(t, h.router, owner, "GET", sent.URL, ""); response.Code != http.StatusOK ||
			response.Body.String() != "kept" {
			t.Fatalf("sent file: %d %s", response.Code, response.Body)
		}
		if response := send(t, h.router, owner, "GET", unsent.URL, ""); response.Code != http.StatusNotFound {
			t.Fatalf("unsent file: %d", response.Code)
		}
	})
}
