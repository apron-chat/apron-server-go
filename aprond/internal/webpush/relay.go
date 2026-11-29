package webpush

import (
	"context"
	"net/http"
)

// relayRequest builds a delivery to a relay (§4.9.2), any target of a kind
// other than webpush: the payload as JSON, or, with keys, encrypted as for
// webpush, with the token, if any, as bearer.
func relayRequest(ctx context.Context, registration Target, payload []byte, urgency string) (*http.Request, error) {
	request, err := post(ctx, registration.URL, payload, registration.Keys, urgency)
	if err != nil {
		return nil, err
	}
	if registration.Token != "" {
		request.Header.Set("Authorization", "Bearer "+registration.Token)
	}
	return request, nil
}
