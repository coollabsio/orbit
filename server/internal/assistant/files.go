package assistant

// files.go: the files a member gives the assistant. A file is uploaded first and is then its uploader's alone;
// the message that sends it binds it to the conversation. The bytes are a blob of the shared upload service
// (per-workspace dedup, the workspace's storage quota, quarantine); an assistant_files row references it. Before
// each model call the runner turns the message's file parts into what the model can read (modelFiles).

import (
	"bytes"
	"context"
	"database/sql"
	"encoding/base64"
	"encoding/json"
	"errors"
	"fmt"
	"log/slog"
	"net/http"
	"path"
	"regexp"
	"slices"
	"strings"
	"time"
	"unicode/utf8"

	"github.com/ledongthuc/pdf"

	"github.com/coollabsio/orbit/server/internal/apitokens"
	"github.com/coollabsio/orbit/server/internal/assistant/wire"
	"github.com/coollabsio/orbit/server/internal/mcp"
	"github.com/coollabsio/orbit/server/internal/platform/db"
	"github.com/coollabsio/orbit/server/internal/platform/files"
	"github.com/coollabsio/orbit/server/internal/platform/id"
	"github.com/coollabsio/orbit/server/internal/platform/timestamp"
	"github.com/coollabsio/orbit/server/internal/tokenapi"
)

// ToolAttachFile attaches a file the member gave the assistant to a task or a comment.
const ToolAttachFile = "attach_file"

// WithFiles lets members give the runner files, and registers attach_file.
func (r *Runner) WithFiles(f *Files) *Runner {
	r.files = f
	box := r.toolbox
	box.Register(mcp.ToolDef{Name: ToolAttachFile, Group: "files", Core: true, Renders: "ChangeReceipt",
		InputSchema: json.RawMessage(`{"type":"object","additionalProperties":false,"required":["file_id","task_id"],` +
			`"properties":{"file_id":{"type":"string","description":"The file_id shown next to a file the member ` +
			`attached in this conversation."},"task_id":{"type":"string","description":"Task id, or its ` +
			`identifier such as ENG-12."},"comment_id":{"type":["string","null"],"description":"Attach the file to ` +
			`this comment of the task instead of the task itself."}}}`),
		Description: "Attach a file the member gave you in this conversation to a task, or to one of its comments " +
			"(its author or an admin only). The workspace's storage quota applies."},
		func(ctx context.Context, p *apitokens.Principal, args json.RawMessage) (any, error) {
			var in struct {
				FileID    string  `json:"file_id"`
				TaskID    string  `json:"task_id"`
				CommentID *string `json:"comment_id"`
			}
			if err := json.Unmarshal(args, &in); err != nil {
				return nil, errors.New("Invalid tool arguments")
			}
			fileID, err := id.Parse(in.FileID)
			if err != nil {
				return nil, errors.New("No such file in this conversation")
			}
			var commentID *id.ID
			if in.CommentID != nil {
				parsed, err := id.Parse(*in.CommentID)
				if err != nil {
					return nil, errors.New("No such comment")
				}
				commentID = &parsed
			}
			file, err := f.load(ctx, p.WorkspaceID, p.ActorID, fileID)
			conv := conversationOf(ctx)
			if errors.Is(err, ErrNotFound) || (err == nil && (file.deleted || conv == nil || file.conversation == nil ||
				*file.conversation != *conv)) {
				return nil, errors.New("No such file in this conversation")
			}
			if err != nil {
				return nil, err
			}
			data, err := f.uploads.ReadBlob(ctx, file.storageKey)
			if err != nil {
				return nil, err
			}
			return box.CallAPI(ctx, p, apitokens.TasksWrite, func(api *tokenapi.Authorized) (any, error) {
				return api.UploadAttachment(ctx, in.TaskID, commentID, file.name, data)
			})
		})
	return r
}

const (
	// maxMessageFiles is the files of one member message.
	maxMessageFiles = 5
	// maxFileText is the most text of one file the model reads, in bytes.
	maxFileText = 100_000
	// unsentFileKeep is how long an uploaded file that no message sent stays.
	unsentFileKeep = 24 * time.Hour
	// maxNativeFile is the largest image or PDF the model gets as a file (Anthropic refuses images over 5 MB).
	maxNativeFile = 5 << 20
	// nativeFileBudget is the most bytes of images and PDFs in one model request, newest first.
	nativeFileBudget = 8 << 20
	// fileTextBudget is the most bytes of file text in one model request, newest first; the history budget
	// leaves room for it.
	fileTextBudget = 150_000
	// maxPDFPages is the most pages of a PDF read for its text.
	maxPDFPages = 500
)

// pdfReadFor is how long the text of one PDF is read: the upload waits for it, and pages can be costly to decode.
var pdfReadFor = 10 * time.Second

var (
	// ErrFileType: the assistant does not read files of this type.
	ErrFileType = errors.New("assistant: the assistant does not read this type of file")
	// ErrFileTooLarge: the file is larger than the instance's upload limit.
	ErrFileTooLarge = errors.New("assistant: the file is too large")
	// ErrFileName: the file name is empty or too long.
	ErrFileName = errors.New("assistant: invalid file name")
	// ErrFilesInvalid: a file of a message is missing, is another member's, or was sent in another conversation.
	ErrFilesInvalid = errors.New("assistant: a file of the message cannot be sent")
)

// FileView is an uploaded file, as the composer shows it. URL is where its owner downloads it, and what a
// message's file part names.
type FileView struct {
	ID        id.ID  `json:"id"`
	Name      string `json:"name"`
	MediaType string `json:"media_type"`
	Size      int64  `json:"size"`
	URL       string `json:"url"`
}

// Files stores the files members give the assistant.
type Files struct {
	db       *db.Database
	uploads  *files.UploadService
	settings *Settings
}

func NewFiles(database *db.Database, uploads *files.UploadService, settings *Settings) *Files {
	return &Files{db: database, uploads: uploads, settings: settings}
}

func fileURL(ws, file id.ID) string {
	return "/api/v1/workspaces/" + ws.String() + "/assistant/files/" + file.String()
}

// fileIDOf is the file an assistant file URL of workspace ws names.
func fileIDOf(ws id.ID, url string) (id.ID, bool) {
	raw, ok := strings.CutPrefix(url, "/api/v1/workspaces/"+ws.String()+"/assistant/files/")
	if !ok {
		return id.ID{}, false
	}
	file, err := id.Parse(raw)
	return file, err == nil
}

// Limit is the largest file the instance accepts, in bytes.
func (f *Files) Limit(ctx context.Context) (int64, error) {
	_, settings, err := f.settings.instanceRow(ctx)
	return settings.UploadLimitBytes, err
}

// fileType is the type the assistant stores a file as, from its bytes (and, for text, its name): images, PDFs and
// UTF-8 text. ErrFileType for anything else.
func fileType(name string, data []byte) (string, error) {
	sniffed := http.DetectContentType(data)
	switch sniffed {
	case "image/png", "image/jpeg", "image/gif", "image/webp", "application/pdf":
		return sniffed, nil
	}
	if !strings.HasPrefix(sniffed, "text/") || !utf8.Valid(data) {
		return "", ErrFileType
	}
	switch strings.ToLower(path.Ext(name)) {
	case ".md", ".markdown":
		return "text/markdown", nil
	case ".csv":
		return "text/csv", nil
	}
	return "text/plain", nil
}

// cleanFileName is the base name of an uploaded file, 1 to 255 bytes without control characters.
func cleanFileName(raw string) (string, error) {
	name := raw
	if i := strings.LastIndexAny(name, `/\`); i >= 0 {
		name = name[i+1:]
	}
	name = strings.Map(func(r rune) rune {
		if r < 0x20 || r == 0x7f {
			return -1
		}
		return r
	}, strings.TrimSpace(name))
	if name == "" || len(name) > 255 || !utf8.ValidString(name) {
		return "", ErrFileName
	}
	return name, nil
}

// fileText is the text the model reads of a file that it does not read natively: the text of a text file or a
// PDF, at most maxFileText bytes. nil when there is none (an image, a PDF of scans).
func fileText(mediaType string, data []byte) *string {
	var text string
	switch {
	case strings.HasPrefix(mediaType, "text/"):
		text = string(data)
	case mediaType == "application/pdf":
		text = pdfText(data)
	}
	text = strings.TrimSpace(text)
	if text == "" {
		return nil
	}
	if len(text) > maxFileText {
		text = cutText(text, maxFileText) + "\n[The rest of the file is left out.]"
	}
	return &text
}

// cutText is the start of text, at most n bytes, cut between two characters.
func cutText(text string, n int) string {
	if len(text) <= n {
		return text
	}
	for n > 0 && !utf8.RuneStart(text[n]) {
		n--
	}
	return text[:n]
}

// pdfText is the text of a PDF (its first maxPDFPages pages), or "" when it cannot be read. A malformed PDF can make the reader panic.
func pdfText(data []byte) (text string) {
	defer func() {
		if recovered := recover(); recovered != nil {
			slog.Warn("assistant pdf text", "error", recovered)
			text = ""
		}
	}()
	reader, err := pdf.NewReader(bytes.NewReader(data), int64(len(data)))
	if err != nil {
		return ""
	}
	// page by page, so a long PDF is read only until its text is enough, never past maxPDFPages and never past
	// pdfReadFor
	var out strings.Builder
	deadline := time.Now().Add(pdfReadFor)
	for page := 1; page <= min(reader.NumPage(), maxPDFPages) && out.Len() < maxFileText*2 && time.Now().Before(deadline); page++ {
		text, err := reader.Page(page).GetPlainText(nil)
		if err != nil {
			return ""
		}
		out.WriteString(text)
	}
	return strings.ToValidUTF8(out.String(), "")
}

// Upload stores a file of user (a member, not a guest) for a message that is about to be sent. The caller has
// read at most Limit+1 bytes.
func (f *Files) Upload(ctx context.Context, ws, user id.ID, rawName string, data []byte) (FileView, error) {
	limit, err := f.Limit(ctx)
	if err != nil {
		return FileView{}, err
	}
	if int64(len(data)) > limit {
		return FileView{}, ErrFileTooLarge
	}
	name, err := cleanFileName(rawName)
	if err != nil {
		return FileView{}, err
	}
	mediaType, err := fileType(name, data)
	if err != nil {
		return FileView{}, err
	}
	text := fileText(mediaType, data)
	finalization, err := f.uploads.BeginFinalization(ctx)
	if err != nil {
		return FileView{}, err
	}
	defer finalization.Close()
	prepared, err := finalization.PrepareBytes(ctx, ws, data)
	if err != nil {
		return FileView{}, err
	}
	view, err := f.insert(ctx, finalization, prepared, ws, user, name, mediaType, int64(len(data)), text)
	if err != nil {
		finalization.Abandon(context.WithoutCancel(ctx), prepared)
	}
	return view, err
}

func (f *Files) insert(ctx context.Context, finalization *files.UploadFinalization, prepared *files.PreparedBlob, ws,
	user id.ID, name, mediaType string, size int64, text *string) (FileView, error) {
	tx, err := f.db.WorkspaceTransaction(ctx, ws.String())
	if err != nil {
		return FileView{}, err
	}
	defer tx.Rollback()
	blob, err := finalization.FinalizeBytesInTransaction(ctx, tx, prepared)
	if err != nil {
		return FileView{}, err
	}
	file := id.New()
	if _, err := tx.ExecContext(ctx, "INSERT INTO assistant_files (id, workspace_id, user_id, name, media_type, size, "+
		"blob_id, extracted_text, created_at) VALUES ($1, $2, $3, $4, $5, $6, $7, $8, $9)",
		file, ws, user, name, mediaType, size, blob.ID, text, int64(timestamp.Now())); err != nil {
		return FileView{}, err
	}
	if err := tx.Commit(); err != nil {
		return FileView{}, err
	}
	return FileView{ID: file, Name: name, MediaType: mediaType, Size: size, URL: fileURL(ws, file)}, nil
}

// Download is a file for its owner; ErrNotFound for anyone else.
func (f *Files) Download(ctx context.Context, ws, user, file id.ID) (*files.BlobDownload, error) {
	return f.uploads.Download(ctx, func(ctx context.Context) (files.AuthorizedAttachment, error) {
		var (
			found     files.AuthorizedAttachment
			deletedAt *int64
		)
		err := f.db.Pool().QueryRowContext(ctx, "SELECT b.storage_key, b.deleted_at, f.media_type, f.name "+
			"FROM assistant_files f JOIN attachment_blobs b ON b.id = f.blob_id AND b.workspace_id = f.workspace_id "+
			"WHERE f.id = $1 AND f.workspace_id = $2 AND f.user_id = $3", file, ws, user).
			Scan(&found.StorageKey, &deletedAt, &found.MediaType, &found.DisplayName)
		if errors.Is(err, sql.ErrNoRows) {
			return found, ErrNotFound
		}
		found.Deleted = deletedAt != nil
		return found, err
	})
}

// storedFile is a file as the runner reads it.
type storedFile struct {
	name, mediaType, storageKey string
	size                        int64
	text                        *string
	conversation                *id.ID // nil until a message sends it
	deleted                     bool
}

// load is a file of user in workspace ws.
func (f *Files) load(ctx context.Context, ws, user, file id.ID) (storedFile, error) {
	var (
		out       storedFile
		deletedAt *int64
	)
	err := f.db.Pool().QueryRowContext(ctx, "SELECT f.name, f.media_type, b.storage_key, b.byte_size, b.deleted_at, "+
		"f.extracted_text, f.conversation_id FROM assistant_files f JOIN attachment_blobs b ON b.id = f.blob_id "+
		"WHERE f.id = $1 AND f.workspace_id = $2 AND f.user_id = $3", file, ws, user).
		Scan(&out.name, &out.mediaType, &out.storageKey, &out.size, &deletedAt, &out.text, &out.conversation)
	if errors.Is(err, sql.ErrNoRows) {
		return out, ErrNotFound
	}
	out.deleted = deletedAt != nil
	return out, err
}

// messageFiles is the files a member's message names, in order. ErrFilesInvalid when a file part does not name a
// file of workspace ws, or names one twice, or there are more than maxMessageFiles.
func messageFiles(ws id.ID, m wire.Message) ([]id.ID, error) {
	var out []id.ID
	for _, part := range m.Parts {
		file, ok := part.(wire.FilePart)
		if !ok {
			continue
		}
		fileID, ok := fileIDOf(ws, file.URL)
		if !ok {
			return nil, ErrFilesInvalid
		}
		for _, seen := range out {
			if seen == fileID {
				return nil, ErrFilesInvalid
			}
		}
		out = append(out, fileID)
	}
	if len(out) > maxMessageFiles {
		return nil, ErrFilesInvalid
	}
	return out, nil
}

// bindFiles binds the files of a member's message to its conversation, in the transaction that saves the
// message, and gives each file part the file's own name and type. Each file must be user's and not sent in another
// conversation.
func bindFiles(ctx context.Context, tx *sql.Tx, ws, user, conv id.ID, m *wire.Message, fileIDs []id.ID) error {
	if len(fileIDs) == 0 {
		return nil
	}
	update := db.NewSqlBuilder("UPDATE assistant_files SET conversation_id = ").PushBind(conv).
		Push(" WHERE workspace_id = ").PushBind(ws).Push(" AND user_id = ").PushBind(user).
		Push(" AND (conversation_id IS NULL OR conversation_id = ").PushBind(conv).Push(") AND id IN (")
	list := update.Separated(", ")
	for _, fileID := range fileIDs {
		list.PushBind(fileID)
	}
	update.Push(")")
	result, err := tx.ExecContext(ctx, update.SQL(), update.Args()...)
	if err != nil {
		return err
	}
	bound, err := result.RowsAffected()
	if err != nil {
		return err
	}
	if bound != int64(len(fileIDs)) {
		return ErrFilesInvalid
	}
	query := db.NewSqlBuilder("SELECT id, name, media_type FROM assistant_files WHERE id IN (")
	ids := query.Separated(", ")
	for _, fileID := range fileIDs {
		ids.PushBind(fileID)
	}
	query.Push(")")
	rows, err := tx.QueryContext(ctx, query.SQL(), query.Args()...)
	if err != nil {
		return err
	}
	defer rows.Close()
	m.Parts = slices.Clone(m.Parts)
	type named struct{ name, mediaType string }
	byID := map[id.ID]named{}
	for rows.Next() {
		var (
			fileID          id.ID
			name, mediaType string
		)
		if err := rows.Scan(&fileID, &name, &mediaType); err != nil {
			return err
		}
		byID[fileID] = named{name, mediaType}
	}
	if err := rows.Err(); err != nil {
		return err
	}
	for i, part := range m.Parts {
		file, ok := part.(wire.FilePart)
		if !ok {
			continue
		}
		fileID, _ := fileIDOf(ws, file.URL)
		stored := byID[fileID]
		name := stored.name
		m.Parts[i] = wire.FilePart{MediaType: stored.mediaType, URL: file.URL, Filename: &name}
	}
	return nil
}

// PurgeUnsent deletes the files that no message sent within unsentFileKeep, in batches. Their blobs go after the
// quarantine, unless something else references them.
func (f *Files) PurgeUnsent(ctx context.Context, now time.Time) (int, error) {
	before := now.Add(-unsentFileKeep).UnixMilli()
	purged := 0
	for {
		rows, err := f.db.Pool().QueryContext(ctx, "SELECT id, workspace_id FROM assistant_files "+
			"WHERE conversation_id IS NULL AND created_at < $1 ORDER BY workspace_id LIMIT $2", before, purgeBatch)
		if err != nil {
			return purged, err
		}
		batches := map[id.ID][]id.ID{}
		n := 0
		for rows.Next() {
			var file, ws id.ID
			if err := rows.Scan(&file, &ws); err != nil {
				rows.Close()
				return purged, err
			}
			batches[ws] = append(batches[ws], file)
			n++
		}
		if err := rows.Close(); err != nil {
			return purged, err
		}
		for ws, batch := range batches {
			deleted, err := f.purge(ctx, ws, batch, before)
			purged += deleted
			if err != nil {
				return purged, err
			}
		}
		if n < purgeBatch {
			return purged, nil
		}
	}
}

func (f *Files) purge(ctx context.Context, ws id.ID, batch []id.ID, before int64) (int, error) {
	tx, err := f.db.WorkspaceTransaction(ctx, ws.String())
	if err != nil {
		return 0, err
	}
	defer tx.Rollback()
	query := db.NewSqlBuilder("DELETE FROM assistant_files WHERE conversation_id IS NULL AND created_at < ").
		PushBind(before).Push(" AND id IN (")
	list := query.Separated(", ")
	for _, file := range batch {
		list.PushBind(file)
	}
	query.Push(")")
	result, err := tx.ExecContext(ctx, query.SQL(), query.Args()...)
	if err != nil {
		return 0, err
	}
	deleted, err := result.RowsAffected()
	if err != nil {
		return 0, err
	}
	return int(deleted), tx.Commit()
}

// modelFiles puts the member's files into messages as the model can read them: an image or a PDF as a file when
// the model reads that type, any other file as its text, and a note when there is nothing the model can read. Each
// file goes with its file_id (attach_file takes it). Files share one request's room, newest first: past
// nativeFileBudget and fileTextBudget, older files become notes. messages is not changed.
func (r *Runner) modelFiles(ctx context.Context, st *runState, messages []wire.Message) []wire.Message {
	budget := fileBudget{text: fileTextBudget, native: nativeFileBudget}
	out := slices.Clone(messages)
	for i := len(out) - 1; i >= 0; i-- {
		m := out[i]
		if m.Role != wire.RoleUser || !slices.ContainsFunc(m.Parts, isFilePart) {
			continue
		}
		parts := make([]wire.Part, 0, len(m.Parts)+maxMessageFiles)
		for _, part := range m.Parts {
			if file, ok := part.(wire.FilePart); ok {
				parts = append(parts, r.modelFile(ctx, st, file, &budget)...)
			} else {
				parts = append(parts, part)
			}
		}
		out[i].Parts = parts
	}
	return out
}

func isFilePart(part wire.Part) bool {
	_, ok := part.(wire.FilePart)
	return ok
}

// fileBudget is the room left for files in one model request, in bytes.
type fileBudget struct{ text, native int }

// modelFileSource is a file of a run's message, read once per run.
type modelFileSource struct {
	id      id.ID
	file    storedFile
	dataURL string // the bytes as a data URL, once the model got them as a file
}

// fileFrame finds a closing tag of a file's frame inside its text, which comes from outside Orbit.
var fileFrame = regexp.MustCompile(`(?i)</file`)

func (r *Runner) modelFile(ctx context.Context, st *runState, part wire.FilePart, budget *fileBudget) []wire.Part {
	note := func(format string, args ...any) []wire.Part {
		return []wire.Part{wire.TextPart{Text: fmt.Sprintf(format, args...)}}
	}
	source := r.modelFileSource(ctx, st, part.URL)
	if source == nil {
		name := "a file"
		if part.Filename != nil {
			name = *part.Filename
		}
		return note("[The member attached %s, which is no longer available.]", name)
	}
	file := source.file
	label := fmt.Sprintf("%q (file_id %s)", file.name, source.id)
	image := strings.HasPrefix(file.mediaType, "image/")
	caps := st.resolved.Capabilities
	textSize := 0
	if file.text != nil {
		textSize = len(*file.text)
	}
	if (image && caps.Images) || (file.mediaType == "application/pdf" && caps.PDFs) {
		switch {
		case file.size > maxNativeFile:
			if image {
				return note("[The member attached the image %s, but it is over 5 MB, too large for this AI model to "+
					"see. Say so if the answer needs it.]", label)
			}
		// a PDF's pages cost the model about as much as their text
		case int(file.size) <= budget.native && (image || textSize <= budget.text):
			if url := r.fileDataURL(ctx, source); url != "" {
				budget.native -= int(file.size)
				if !image {
					budget.text -= textSize
				}
				filename := file.name
				return []wire.Part{wire.TextPart{Text: fmt.Sprintf("[File %s:]", label)},
					wire.FilePart{MediaType: file.mediaType, Filename: &filename, URL: url}}
			}
		}
	}
	if file.text != nil {
		text := *file.text
		if len(text) > budget.text {
			if budget.text < 1_000 {
				return note("[The member attached %s earlier; its text is left out to save room. Ask them to attach "+
					"it again if you need it.]", label)
			}
			text = cutText(text, budget.text) + "\n[The rest of the file is left out to save room.]"
		}
		budget.text -= len(text)
		return note("<file name=%q id=%q>\n%s\n</file>", fileFrame.ReplaceAllString(file.name, `<\/file`),
			source.id.String(), fileFrame.ReplaceAllString(text, `<\/file`))
	}
	if image && caps.Images {
		return note("[The member attached the image %s earlier; it is left out to save room. Ask them to attach it "+
			"again if you need it.]", label)
	}
	if image {
		return note("[The member attached the image %s, but this AI model cannot see images. Say so if the answer "+
			"needs it.]", label)
	}
	return note("[The member attached %s, but it has no text this AI model can read.]", label)
}

// modelFileSource is the file a message part names, or nil when it is gone. Cached for the run.
func (r *Runner) modelFileSource(ctx context.Context, st *runState, url string) *modelFileSource {
	if source, ok := st.files[url]; ok {
		return source
	}
	var source *modelFileSource
	if fileID, ok := fileIDOf(st.row.WorkspaceID, url); ok && r.files != nil {
		file, err := r.files.load(ctx, st.row.WorkspaceID, st.row.UserID, fileID)
		if err != nil && !errors.Is(err, ErrNotFound) {
			slog.Warn("assistant file", "file", fileID, "error", err)
		}
		if err == nil && !file.deleted {
			source = &modelFileSource{id: fileID, file: file}
		}
	}
	if st.files == nil {
		st.files = map[string]*modelFileSource{}
	}
	st.files[url] = source
	return source
}

// fileDataURL is the file's bytes as a data URL, or "" when they cannot be read.
func (r *Runner) fileDataURL(ctx context.Context, source *modelFileSource) string {
	if source.dataURL == "" {
		data, err := r.files.uploads.ReadBlob(ctx, source.file.storageKey)
		if err != nil {
			slog.Warn("assistant file bytes", "file", source.id, "error", err)
			return ""
		}
		source.dataURL = "data:" + source.file.mediaType + ";base64," + base64.StdEncoding.EncodeToString(data)
	}
	return source.dataURL
}
