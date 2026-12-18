package push

import (
	"bytes"
	"context"
	"encoding/json"
	"fmt"
	"io"
	"net/http"

	"github.com/coollabsio/orbit/server/internal/platform/jsonx"
)

// RelayClient sends native iOS pushes through the push relay (POST <relay>/push/v1/push).
type RelayClient struct {
	client *http.Client
	url    string
}

// NewRelayClient is a client of the relay at baseURL, which has no trailing slash.
func NewRelayClient(baseURL string) *RelayClient {
	return &RelayClient{client: &http.Client{CheckRedirect: noRedirects}, url: baseURL + "/push/v1/push"}
}

type relayPush struct {
	Device string `json:"device"`
	ApnsMessage
}

func (r *RelayClient) Send(ctx context.Context, device ApnsDevice, message ApnsMessage) error {
	body, err := jsonx.Marshal(relayPush{Device: device.Device, ApnsMessage: message})
	if err != nil {
		return failed("relay request: " + err.Error())
	}
	ctx, cancel := context.WithTimeout(ctx, sendTimeout)
	defer cancel()
	request, err := http.NewRequestWithContext(ctx, http.MethodPost, r.url, bytes.NewReader(body))
	if err != nil {
		return failed("relay request: " + err.Error())
	}
	request.Header.Set("content-type", "application/json")
	response, err := r.client.Do(request)
	if err != nil {
		return busy("the push relay did not answer")
	}
	defer response.Body.Close()
	var refusal struct {
		Error string `json:"error"`
	}
	answer, _ := io.ReadAll(io.LimitReader(response.Body, 4<<10))
	if json.Unmarshal(answer, &refusal) != nil {
		refusal.Error = ""
	}
	switch status := response.StatusCode; {
	case status == http.StatusNoContent:
		return nil
	// 410 is also the answer for a blob that no longer opens (the relay's seal key changed); the app registers again
	// on its next start. A 400 is a bad notice, not a bad phone, so the phone stays.
	case status == http.StatusGone:
		return gone()
	case status == http.StatusServiceUnavailable:
		return busy(fmt.Sprintf("push relay status %d %s", status, refusal.Error))
	default:
		return failed(fmt.Sprintf("push relay status %d %s", status, refusal.Error))
	}
}
