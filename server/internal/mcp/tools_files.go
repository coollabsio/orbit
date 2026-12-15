package mcp

// Task attachments and doc files, with the bytes as base64.

import (
	"context"
	"encoding/base64"
	"encoding/json"
	"fmt"
	"net/http"
	"strings"

	"github.com/coollabsio/orbit/server/internal/tokenapi"
)

// maxUploadBytes is the largest file that an upload tool takes; bigger ones go through the REST upload.
const maxUploadBytes = 1024 * 1024

type attachmentArgs struct {
	TaskID       string  `json:"task_id"`
	CommentID    *string `json:"comment_id"`
	AttachmentID string  `json:"attachment_id"`
}

// decodeBase64 is decode: standard base64 with padding, at most maxUploadBytes.
func decodeBase64(raw string) ([]byte, error) {
	tooLarge := invalidParams("content_base64 holds more than 1 MiB; upload larger files through the public REST API (multipart)")
	if len(raw) > (maxUploadBytes+2)/3*4 {
		return nil, tooLarge
	}
	trimmed := strings.TrimSpace(raw)
	// Go's decoder skips line breaks; the 0.5.1 server refused them.
	if strings.ContainsAny(trimmed, "\r\n") {
		return nil, invalidParams("content_base64 is not valid base64")
	}
	data, err := base64.StdEncoding.Strict().DecodeString(trimmed)
	if err != nil {
		return nil, invalidParams("content_base64 is not valid base64")
	}
	if len(data) > maxUploadBytes {
		return nil, tooLarge
	}
	return data, nil
}

// inline is the download as tool output: the bytes inline up to the limit, else only download_path.
func inline(download *tokenapi.FileDownload) (any, error) {
	if download.Blob.Deleted {
		download.Blob.Reader.Close()
		return map[string]any{"deleted": true, "content_type": nil, "size_bytes": nil, "content_base64": nil,
			"download_path": download.DownloadPath}, nil
	}
	contentType := download.Blob.Metadata.ContentType
	data, err := download.ReadCapped(tokenapi.MaxInlineDownloadBytes)
	if err != nil {
		return nil, err
	}
	out := map[string]any{"deleted": false, "content_type": contentType, "size_bytes": nil, "content_base64": nil,
		"download_path": download.DownloadPath, "inline_limit_bytes": tokenapi.MaxInlineDownloadBytes}
	if data != nil {
		out["size_bytes"] = len(data)
		out["content_base64"] = base64.StdEncoding.EncodeToString(data)
	}
	return out, nil
}

// maxImageBytes is the largest image that read_task_attachment and read_doc_file return: its base64 stays under the 5 MB image limit
// of common model APIs.
var maxImageBytes = 3 * 1024 * 1024

// imageTypes are the image types that models read, as http.DetectContentType names them.
var imageTypes = map[string]bool{"image/png": true, "image/jpeg": true, "image/gif": true, "image/webp": true}

// image is a tool result that is one MCP image content block.
type image struct {
	data     []byte
	mimeType string
}

// readImage reads the download as an image: the type comes from the bytes, not from the stored metadata. fallback is
// the download tool to name for a file that is not shown.
func readImage(download *tokenapi.FileDownload, fallback string) (image, error) {
	if download.Blob.Deleted {
		download.Blob.Reader.Close()
		return image{}, refusal("The file was deleted")
	}
	data, err := download.ReadCapped(maxImageBytes)
	if err != nil {
		return image{}, err
	}
	if data == nil {
		return image{}, refusal(fmt.Sprintf("The file is larger than %d MiB; use %s for its download_path",
			maxImageBytes/(1024*1024), fallback))
	}
	mimeType := http.DetectContentType(data)
	if !imageTypes[mimeType] {
		return image{}, refusal("The file is not a PNG, JPEG, GIF or WebP image; use " + fallback)
	}
	return image{data: data, mimeType: mimeType}, nil
}

// docFile is the doc file that the page_id and file_id arguments name.
func docFile(ctx context.Context, api *tokenapi.Authorized, args map[string]json.RawMessage) (*tokenapi.FileDownload, error) {
	var a struct {
		PageID string `json:"page_id"`
		FileID string `json:"file_id"`
	}
	if err := decode(args, &a); err != nil {
		return nil, err
	}
	pageID, fileID, err := two(a.PageID, a.FileID)
	if err != nil {
		return nil, err
	}
	return api.DownloadDocFile(ctx, pageID, fileID)
}

func init() {
	register("list_task_attachments", func(ctx context.Context, api *tokenapi.Authorized, args map[string]json.RawMessage) (any, error) {
		var a struct {
			TaskID    string  `json:"task_id"`
			CommentID *string `json:"comment_id"`
			Cursor    *string `json:"cursor"`
			Limit     *uint   `json:"limit"`
		}
		if err := decode(args, &a); err != nil {
			return nil, err
		}
		commentID, err := optionalID(a.CommentID)
		if err != nil {
			return nil, err
		}
		return api.Attachments(ctx, a.TaskID, commentID, a.Cursor, limit(a.Limit))
	})
	register("upload_task_attachment", func(ctx context.Context, api *tokenapi.Authorized, args map[string]json.RawMessage) (any, error) {
		var a struct {
			TaskID        string  `json:"task_id"`
			CommentID     *string `json:"comment_id"`
			Filename      string  `json:"filename"`
			ContentBase64 string  `json:"content_base64"`
		}
		if err := decode(args, &a); err != nil {
			return nil, err
		}
		commentID, err := optionalID(a.CommentID)
		if err != nil {
			return nil, err
		}
		data, err := decodeBase64(a.ContentBase64)
		if err != nil {
			return nil, err
		}
		return api.UploadAttachment(ctx, a.TaskID, commentID, a.Filename, data)
	})
	register("delete_task_attachment", func(ctx context.Context, api *tokenapi.Authorized, args map[string]json.RawMessage) (any, error) {
		var a attachmentArgs
		if err := decode(args, &a); err != nil {
			return nil, err
		}
		commentID, err := optionalID(a.CommentID)
		if err != nil {
			return nil, err
		}
		attachmentID, err := id1(a.AttachmentID)
		if err != nil {
			return nil, err
		}
		if err := api.DeleteAttachment(ctx, a.TaskID, commentID, attachmentID); err != nil {
			return nil, err
		}
		return deleted, nil
	})
	register("download_task_attachment", func(ctx context.Context, api *tokenapi.Authorized, args map[string]json.RawMessage) (any, error) {
		var a attachmentArgs
		if err := decode(args, &a); err != nil {
			return nil, err
		}
		commentID, err := optionalID(a.CommentID)
		if err != nil {
			return nil, err
		}
		attachmentID, err := id1(a.AttachmentID)
		if err != nil {
			return nil, err
		}
		download, err := api.DownloadAttachment(ctx, a.TaskID, commentID, attachmentID)
		if err != nil {
			return nil, err
		}
		return inline(download)
	})
	register("read_task_attachment", func(ctx context.Context, api *tokenapi.Authorized, args map[string]json.RawMessage) (any, error) {
		var a attachmentArgs
		if err := decode(args, &a); err != nil {
			return nil, err
		}
		commentID, err := optionalID(a.CommentID)
		if err != nil {
			return nil, err
		}
		attachmentID, err := id1(a.AttachmentID)
		if err != nil {
			return nil, err
		}
		download, err := api.DownloadAttachment(ctx, a.TaskID, commentID, attachmentID)
		if err != nil {
			return nil, err
		}
		return readImage(download, "download_task_attachment")
	})
	register("upload_doc_file", func(ctx context.Context, api *tokenapi.Authorized, args map[string]json.RawMessage) (any, error) {
		var a struct {
			PageID        string `json:"page_id"`
			Filename      string `json:"filename"`
			ContentBase64 string `json:"content_base64"`
		}
		if err := decode(args, &a); err != nil {
			return nil, err
		}
		data, err := decodeBase64(a.ContentBase64)
		if err != nil {
			return nil, err
		}
		pageID, err := id1(a.PageID)
		if err != nil {
			return nil, err
		}
		return api.UploadDocFile(ctx, pageID, a.Filename, data)
	})
	register("download_doc_file", func(ctx context.Context, api *tokenapi.Authorized, args map[string]json.RawMessage) (any, error) {
		download, err := docFile(ctx, api, args)
		if err != nil {
			return nil, err
		}
		return inline(download)
	})
	register("read_doc_file", func(ctx context.Context, api *tokenapi.Authorized, args map[string]json.RawMessage) (any, error) {
		download, err := docFile(ctx, api, args)
		if err != nil {
			return nil, err
		}
		return readImage(download, "download_doc_file")
	})
}
