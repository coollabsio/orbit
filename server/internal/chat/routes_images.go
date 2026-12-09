package chat

// routes_images.go is the custom emoji and the custom stickers
// share an image upload (one multipart `file` field) that is checked by its magic bytes, and the answer that
// serves a stored image.

import (
	"bytes"
	"context"
	"errors"
	"io"
	"mime"
	"mime/multipart"
	"net/http"

	"github.com/coollabsio/orbit/server/internal/httpx"
	"github.com/coollabsio/orbit/server/internal/platform/id"
)

// imageRules is the limit of one kind of image and the problems of its upload (ImageRules).
type imageRules struct {
	maxBytes        int
	tooLargeCode    string
	tooLargeDetail  string
	invalidCode     string
	authorize       func(h *routes, c *httpx.Ctx, k call) error
	create          func(h *routes, c *httpx.Ctx, k call, name, mimeType string, image []byte) error
	remove          func(h *routes, c *httpx.Ctx, k call, imageID id.ID) error
	read            func(h *routes, c *httpx.Ctx, k call, imageID id.ID) (*storedImage, error)
	list            func(h *routes, c *httpx.Ctx, k call) error
	idPathParameter string
}

// requestBytes is the request limit of an upload: the image and the multipart framing around it.
func (r *imageRules) requestBytes() int64 { return int64(r.maxBytes) + 16*1024 }

var emojiRules = imageRules{
	maxBytes:        EmojiMaxBytes,
	tooLargeCode:    "emoji_too_large",
	tooLargeDetail:  "The image must be at most 256 KiB.",
	invalidCode:     "invalid_emoji",
	idPathParameter: "emoji_id",
	authorize: func(h *routes, c *httpx.Ctx, k call) error {
		return h.store.AuthorizeEmoji(c.Context(), k.workspaceID, k.actorID)
	},
	create: func(h *routes, c *httpx.Ctx, k call, name, mimeType string, image []byte) error {
		written, _, err := publish(c.Context(), h, k.workspaceID, k.actorID,
			func(ctx context.Context) (*Written[CustomEmojiRecord], error) {
				return h.store.CreateEmoji(ctx, k.workspaceID, k.actorID, name, mimeType, image)
			})
		if err != nil {
			return problem(err)
		}
		return c.Created(written.Value)
	},
	remove: func(h *routes, c *httpx.Ctx, k call, imageID id.ID) error {
		_, _, err := publish(c.Context(), h, k.workspaceID, k.actorID,
			func(ctx context.Context) (*Written[struct{}], error) {
				return h.store.DeleteEmoji(ctx, k.workspaceID, k.actorID, imageID)
			})
		return err
	},
	read: func(h *routes, c *httpx.Ctx, k call, imageID id.ID) (*storedImage, error) {
		return h.store.EmojiImage(c.Context(), k.workspaceID, k.actorID, imageID)
	},
	list: func(h *routes, c *httpx.Ctx, k call) error {
		list, err := h.store.ListEmoji(c.Context(), k.workspaceID, k.actorID)
		return read(c, list, err)
	},
}

var stickerRules = imageRules{
	maxBytes:        StickerMaxBytes,
	tooLargeCode:    "sticker_too_large",
	tooLargeDetail:  "The image must be at most 512 KiB.",
	invalidCode:     "invalid_sticker",
	idPathParameter: "sticker_id",
	authorize: func(h *routes, c *httpx.Ctx, k call) error {
		return h.store.AuthorizeSticker(c.Context(), k.workspaceID, k.actorID)
	},
	create: func(h *routes, c *httpx.Ctx, k call, name, mimeType string, image []byte) error {
		written, _, err := publish(c.Context(), h, k.workspaceID, k.actorID,
			func(ctx context.Context) (*Written[CustomStickerRecord], error) {
				return h.store.CreateSticker(ctx, k.workspaceID, k.actorID, name, mimeType, image)
			})
		if err != nil {
			return problem(err)
		}
		return c.Created(written.Value)
	},
	remove: func(h *routes, c *httpx.Ctx, k call, imageID id.ID) error {
		_, _, err := publish(c.Context(), h, k.workspaceID, k.actorID,
			func(ctx context.Context) (*Written[struct{}], error) {
				return h.store.DeleteSticker(ctx, k.workspaceID, k.actorID, imageID)
			})
		return err
	},
	read: func(h *routes, c *httpx.Ctx, k call, imageID id.ID) (*storedImage, error) {
		return h.store.StickerImage(c.Context(), k.workspaceID, k.actorID, imageID)
	},
	list: func(h *routes, c *httpx.Ctx, k call) error {
		list, err := h.store.ListStickers(c.Context(), k.workspaceID, k.actorID)
		return read(c, list, err)
	},
}

func init() {
	extraRoutes = append(extraRoutes, func(r *httpx.Router, h *routes) {
		const ws = "/api/v1/workspaces/{workspace_id}"
		for _, route := range []struct {
			path  string
			rules *imageRules
		}{{ws + "/chat/emoji", &emojiRules}, {ws + "/chat/stickers", &stickerRules}} {
			rules := route.rules
			r.Handle("GET "+route.path, func(c *httpx.Ctx) error { return h.listImages(c, rules) })
			r.Handle("POST "+route.path, func(c *httpx.Ctx) error { return h.createImage(c, rules) })
			r.Handle("DELETE "+route.path+"/{"+rules.idPathParameter+"}",
				func(c *httpx.Ctx) error { return h.deleteImage(c, rules) })
			r.Handle("GET "+route.path+"/{"+rules.idPathParameter+"}/image",
				func(c *httpx.Ctx) error { return h.getImage(c, rules) })
		}
	})
}

func (h *routes) listImages(c *httpx.Ctx, rules *imageRules) error {
	k, err := h.enter(c)
	if err != nil {
		return err
	}
	return rules.list(h, c, k)
}

// imageQuery is ChatEmojiQuery and ChatStickerQuery.
type imageQuery struct {
	Name string `json:"name"`
}

// createImage adds an emoji or a sticker. Only workspace owners and admins.
func (h *routes) createImage(c *httpx.Ctx, rules *imageRules) error {
	// The extractors first: the query, then the multipart body's boundary (a text 400).
	var query imageQuery
	if err := c.DecodeQuery(&query); err != nil {
		return err
	}
	reader, ok := imageMultipart(c.R)
	if !ok {
		plainText(c.W, http.StatusBadRequest, "Invalid `boundary` for `multipart/form-data` request")
		return nil
	}
	k, err := h.enter(c)
	if err != nil {
		return err
	}
	// Authorize before the body is read.
	if err := rules.authorize(h, c, k); err != nil {
		return problem(err)
	}
	c.R.Body = http.MaxBytesReader(c.W, c.R.Body, rules.requestBytes())
	image, mimeType, err := readImageUpload(reader, rules)
	if err != nil {
		return err
	}
	return rules.create(h, c, k, query.Name, mimeType, image)
}

func (h *routes) deleteImage(c *httpx.Ctx, rules *imageRules) error {
	k, err := h.enter(c)
	if err != nil {
		return err
	}
	imageID, err := pathID(c, rules.idPathParameter)
	if err != nil {
		return err
	}
	if err := rules.remove(h, c, k, imageID); err != nil {
		return problem(err)
	}
	return c.NoContent()
}

// getImage is the image of an emoji or a sticker. It never changes, so browsers keep it.
func (h *routes) getImage(c *httpx.Ctx, rules *imageRules) error {
	k, err := h.enter(c)
	if err != nil {
		return err
	}
	imageID, err := pathID(c, rules.idPathParameter)
	if err != nil {
		return err
	}
	image, err := rules.read(h, c, k, imageID)
	if err != nil {
		return problem(err)
	}
	return imageResponse(c, image)
}

// imageMultipart is the reader of a multipart/form-data body, or false (a missing or invalid boundary).
func imageMultipart(r *http.Request) (*multipart.Reader, bool) {
	mediaType, params, err := mime.ParseMediaType(r.Header.Get("Content-Type"))
	if err != nil || mediaType != "multipart/form-data" || params["boundary"] == "" {
		return nil, false
	}
	return multipart.NewReader(bodyOf(r), params["boundary"]), true
}

// bodyOf reads r.Body at the time of each read, so a limit set on the request after the reader was made holds.
func bodyOf(r *http.Request) io.Reader {
	return readerFunc(func(p []byte) (int, error) { return r.Body.Read(p) })
}

type readerFunc func(p []byte) (int, error)

func (f readerFunc) Read(p []byte) (int, error) { return f(p) }

// readImageUpload reads the `file` field of an upload: the bytes of the image and its type (read_upload). The last
// `file` field wins; other fields are read and dropped.
func readImageUpload(reader *multipart.Reader, rules *imageRules) ([]byte, string, error) {
	invalidMultipart := httpx.NewError(http.StatusBadRequest, "invalid_multipart", "Invalid multipart upload",
		"Send the image as the multipart field \"file\".")
	tooLarge := httpx.NewError(http.StatusRequestEntityTooLarge, rules.tooLargeCode, "Image too large",
		rules.tooLargeDetail)
	failure := func(err error) error {
		var maxBytes *http.MaxBytesError
		if errors.As(err, &maxBytes) {
			return tooLarge
		}
		return invalidMultipart
	}
	var image []byte
	found := false
	for {
		part, err := reader.NextRawPart()
		if err == io.EOF {
			break
		}
		if err != nil {
			return nil, "", failure(err)
		}
		data, err := io.ReadAll(part)
		if err != nil {
			return nil, "", failure(err)
		}
		if part.FormName() == "file" {
			image, found = data, true
		}
	}
	if !found {
		return nil, "", invalidMultipart
	}
	if len(image) > rules.maxBytes {
		return nil, "", tooLarge
	}
	mimeType, ok := imageMIMEType(image)
	if !ok {
		return nil, "", httpx.NewError(http.StatusUnprocessableEntity, rules.invalidCode, "Invalid image",
			"Upload a PNG, JPEG, WebP or GIF image.")
	}
	return image, mimeType, nil
}

// imageMIMEType is the image type by its magic bytes; anything else (SVG included) is refused.
func imageMIMEType(image []byte) (string, bool) {
	switch {
	case bytes.HasPrefix(image, []byte("\x89PNG\r\n\x1a\n")):
		return "image/png", true
	case bytes.HasPrefix(image, []byte{0xff, 0xd8, 0xff}):
		return "image/jpeg", true
	case len(image) >= 12 && bytes.HasPrefix(image, []byte("RIFF")) && string(image[8:12]) == "WEBP":
		return "image/webp", true
	case bytes.HasPrefix(image, []byte("GIF87a")), bytes.HasPrefix(image, []byte("GIF89a")):
		return "image/gif", true
	}
	return "", false
}

// imageResponse is a stored image. An image that is replaced has a new id, so a new URL: browsers keep it.
func imageResponse(c *httpx.Ctx, image *storedImage) error {
	if !validHeaderValue(image.MimeType) {
		return problem(errors.New("the stored image type is not a header value"))
	}
	header := c.W.Header()
	header.Set("Content-Type", image.MimeType)
	header.Set("X-Content-Type-Options", "nosniff")
	header.Set("Cache-Control", "private, max-age=31536000, immutable")
	c.W.WriteHeader(http.StatusOK)
	_, _ = c.W.Write(image.Bytes)
	return nil
}

// validHeaderValue accepts visible ASCII, space and tab, or bytes above 0x7f.
func validHeaderValue(value string) bool {
	for i := 0; i < len(value); i++ {
		if b := value[i]; (b < 0x20 && b != '\t') || b == 0x7f {
			return false
		}
	}
	return true
}
