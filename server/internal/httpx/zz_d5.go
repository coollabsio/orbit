package httpx

import (
	"errors"
	"io"
	"net/http"

	"github.com/coollabsio/orbit/server/internal/platform/jsonx"
)

// DecodeStrict decodes body into dst with the field rules of DecodeJSON (unknown, missing required, null for a
// plain field: error). Use it in the UnmarshalJSON of a nested request struct that has
// no unknown fields and required fields, so the nested struct follows the same rules.
func DecodeStrict(body []byte, dst any) error { return decodeStrict(body, dst) }

// DecodeJSONObject reads a JSON object body as a map of any JSON values: numbers stay json.Number. The content type and size rules are those of
// DecodeJSON; anything but an object is 400.
func (c *Ctx) DecodeJSONObject() (map[string]any, error) {
	if !isJSONContentType(c.R.Header.Get("Content-Type")) {
		return nil, invalidBody()
	}
	body, err := io.ReadAll(c.R.Body)
	if err != nil {
		var tooLarge *http.MaxBytesError
		if errors.As(err, &tooLarge) {
			return nil, TooLarge()
		}
		return nil, invalidBody()
	}
	var out map[string]any
	if err := jsonx.Decode(body, &out); err != nil || out == nil {
		return nil, invalidBody()
	}
	return out, nil
}
