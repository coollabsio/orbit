package attachments

import (
	"context"
	"errors"
	"io"
	"mime"
	"mime/multipart"
	"net/http"

	"github.com/coollabsio/orbit/server/internal/platform/files"
	"github.com/coollabsio/orbit/server/internal/platform/id"
)

var (
	// ErrUploadTooLarge: the request or its file went over the transport limit (StageFailure::TooLarge).
	ErrUploadTooLarge = errors.New("the upload exceeds the request size limit")
	// ErrInvalidMultipart: not multipart, no `file` field, more than one file, or a malformed body
	// (StageFailure::InvalidMultipart).
	ErrInvalidMultipart = errors.New("the request is not a multipart upload of one file")
)

// Staged is the staged file of an upload request (StagedRequest). Call Complete once a reference holds it;
// until then Discard (deferred) gives it up.
type Staged struct {
	Upload  *files.StagedUpload
	uploads *files.UploadService
}

// Complete keeps the staged file: something references it now.
func (s *Staged) Complete() { s.Upload = nil }

// Discard gives up the staged file unless Complete ran; also after the client went away.
func (s *Staged) Discard(ctx context.Context) {
	if s.Upload != nil {
		_ = s.uploads.Discard(context.WithoutCancel(ctx), s.Upload)
		s.Upload = nil
	}
}

// multipartReader is the reader of a multipart/form-data body, or false (the request is rejected as not multipart).
func multipartReader(r *http.Request) (*multipart.Reader, bool) {
	mediaType, params, err := mime.ParseMediaType(r.Header.Get("Content-Type"))
	if err != nil || mediaType != "multipart/form-data" || params["boundary"] == "" {
		return nil, false
	}
	return multipart.NewReader(r.Body, params["boundary"]), true
}

// partNames are the field name and the file name of a part as the client sent them (the file name is not cut to
// its base name, unlike Part.FileName); hasFile is false without a filename parameter.
func partNames(part *multipart.Part) (name, fileName string, hasFile bool) {
	_, params, err := mime.ParseMediaType(part.Header.Get("Content-Disposition"))
	if err != nil {
		return "", "", false
	}
	fileName, hasFile = params["filename"]
	return params["name"], fileName, hasFile
}

// readFailure classifies an error of reading the body: over the size limit, or malformed.
func readFailure(err error) error {
	var tooLarge *http.MaxBytesError
	if errors.As(err, &tooLarge) {
		return ErrUploadTooLarge
	}
	return ErrInvalidMultipart
}

// partReader marks the errors of reading a part, so they are told apart from the upload service's own errors.
type partReader struct{ part *multipart.Part }

// partError is a failed read of the file part: ErrUploadTooLarge or ErrInvalidMultipart, and the kind that
// the upload service sees (files.ErrBodyTooLarge or files.ErrBodyInvalid).
type partError struct{ err, kind error }

func (e *partError) Error() string   { return e.err.Error() }
func (e *partError) Unwrap() []error { return []error{e.err, e.kind} }

func (r partReader) Read(p []byte) (int, error) {
	n, err := r.part.Read(p)
	if err != nil && err != io.EOF {
		failure := readFailure(err)
		kind := files.ErrBodyInvalid
		if failure == ErrUploadTooLarge {
			kind = files.ErrBodyTooLarge
		}
		err = &partError{err: failure, kind: kind}
	}
	return n, err
}

// StageSingleFile streams the single `file` field of a multipart request into a staged upload
// (stage_single_file). Authorize the caller before calling it: it reads the body. Other fields without a file
// are ignored. Errors: ErrUploadTooLarge, ErrInvalidMultipart, or an error of the upload service. A failed read of
// the file part is both ErrUploadTooLarge or ErrInvalidMultipart and files.ErrBodyTooLarge or files.ErrBodyInvalid
// for the callers that answer the two apart.
func StageSingleFile(ctx context.Context, uploads *files.UploadService, r *http.Request, workspaceID,
	actorID id.ID) (*Staged, error) {
	reader, ok := multipartReader(r)
	if !ok {
		return nil, ErrInvalidMultipart
	}
	staged := &Staged{uploads: uploads}
	fail := func(err error) (*Staged, error) {
		staged.Discard(ctx)
		return nil, err
	}
	var received uint64
	for {
		part, err := reader.NextRawPart()
		if err == io.EOF {
			break
		}
		if err != nil {
			return fail(readFailure(err))
		}
		name, fileName, hasFile := partNames(part)
		if name != "file" {
			if hasFile {
				return fail(ErrInvalidMultipart)
			}
			continue
		}
		if staged.Upload != nil {
			return fail(ErrInvalidMultipart)
		}
		if !hasFile {
			fileName = "attachment"
		}
		upload, err := uploads.StageInRequest(ctx, workspaceID, actorID, fileName, received, partReader{part})
		if err != nil {
			var failure *partError
			if errors.As(err, &failure) {
				return fail(failure)
			}
			return fail(err)
		}
		received += upload.SizeBytes
		staged.Upload = upload
	}
	if staged.Upload == nil {
		return nil, ErrInvalidMultipart
	}
	return staged, nil
}
