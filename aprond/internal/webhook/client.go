package webhook

import (
	"bytes"
	"context"
	"errors"
	"io"
	"net"
	"net/http"
	"strconv"
	"strings"
	"syscall"
	"time"

	"github.com/apron-chat/apron-server-go/aprond/internal/webpush"
)

const (
	// Timeout bounds a call or a verification, from connecting to the end
	// of the answer: a call succeeds only on a 2xx within it (§4.9.4).
	Timeout = 30 * time.Second
	// MaxAnswerBytes bounds the body of a 2xx answer that is read, for its
	// frames; a longer one is read no further and runs none.
	MaxAnswerBytes = 1 << 20
	// maxDrain is how much of another answer is read so that its
	// connection can be reused.
	maxDrain = 64 << 10
)

// Client sends calls and verifications. Unless internal addresses are
// allowed, it connects only to public ones, checked on the dialed address
// so that DNS cannot redirect it, and it never follows a redirect.
type Client struct {
	http *http.Client
}

// NewClient returns a client, which refuses internal addresses unless
// allowInternal.
func NewClient(allowInternal bool) *Client {
	dialer := &net.Dialer{Timeout: 10 * time.Second}
	if !allowInternal {
		dialer.Control = func(_, address string, _ syscall.RawConn) error {
			host, _, err := net.SplitHostPort(address)
			if err != nil {
				return err
			}
			if !webpush.PublicAddress(host) {
				return errors.New("webhook url resolves to an internal address")
			}
			return nil
		}
	}
	transport := &http.Transport{
		DialContext:         dialer.DialContext,
		TLSHandshakeTimeout: 10 * time.Second,
		ForceAttemptHTTP2:   true,
		MaxIdleConnsPerHost: 4,
		MaxIdleConns:        64,
		IdleConnTimeout:     90 * time.Second,
	}
	return &Client{http: &http.Client{
		Timeout:   Timeout,
		Transport: transport,
		CheckRedirect: func(*http.Request, []*http.Request) error {
			return http.ErrUseLastResponse
		},
	}}
}

// DialWith makes the client connect with dial in place of the network,
// such as to a test's endpoint on net.Pipes.
func (c *Client) DialWith(dial func(ctx context.Context, network, address string) (net.Conn, error)) {
	c.http.Transport.(*http.Transport).DialContext = dial
}

// Request is one POST to a webhook: a call, or, with Challenge, a
// verification.
type Request struct {
	URL        string
	Keys       []*Key
	EndpointID string
	// MsgID is the webhook-id, which has no dot.
	MsgID string
	Body  []byte
	// Challenge, if set, is sent as webhook-challenge: the request is a
	// verification.
	Challenge string
	// Now is the time of the attempt, whose seconds are the
	// webhook-timestamp.
	Now time.Time
}

// Response is what the webhook answered.
type Response struct {
	// Status is the HTTP status, 0 when nothing answered, and Err then why.
	Status int
	Err    error
	// RetryAfter is the answer's Retry-After, 0 without one.
	RetryAfter time.Duration
	// Body is a 2xx answer's body, if it is at most MaxAnswerBytes;
	// TooLarge reports a longer one, which is not kept.
	Body     []byte
	TooLarge bool
	// ChallengeResponse is the webhook-challenge-response header.
	ChallengeResponse string
}

// OK reports a 2xx answer.
func (r Response) OK() bool { return r.Status >= 200 && r.Status < 300 }

// Send POSTs the request as application/json with Standard Webhooks'
// headers, and returns the answer.
func (c *Client) Send(ctx context.Context, r Request) Response {
	ctx, cancel := context.WithTimeout(ctx, Timeout)
	defer cancel()
	request, err := http.NewRequestWithContext(ctx, http.MethodPost, r.URL, bytes.NewReader(r.Body))
	if err != nil {
		return Response{Err: err}
	}
	timestamp := r.Now.Unix()
	request.Header.Set("Content-Type", "application/json")
	request.Header.Set("User-Agent", "aprond-webhook")
	request.Header.Set("webhook-id", r.MsgID)
	request.Header.Set("webhook-timestamp", strconv.FormatInt(timestamp, 10))
	request.Header.Set("webhook-signature", Sign(r.Keys, r.EndpointID, r.MsgID, timestamp, r.Body))
	if r.Challenge != "" {
		request.Header.Set("webhook-challenge", r.Challenge)
	}
	response, err := c.http.Do(request)
	if err != nil {
		return Response{Err: err}
	}
	defer response.Body.Close()
	out := Response{
		Status:            response.StatusCode,
		RetryAfter:        retryAfter(response.Header.Get("Retry-After"), r.Now),
		ChallengeResponse: response.Header.Get("webhook-challenge-response"),
	}
	if !out.OK() || r.Challenge != "" {
		_, _ = io.Copy(io.Discard, io.LimitReader(response.Body, maxDrain))
		return out
	}
	body, err := io.ReadAll(io.LimitReader(response.Body, MaxAnswerBytes+1))
	switch {
	case err != nil:
		// An answer cut off within the time is no answer.
		return Response{Err: err}
	case len(body) > MaxAnswerBytes:
		out.TooLarge = true
	default:
		out.Body = body
	}
	return out
}

// retryAfter reads a Retry-After header: seconds, or an HTTP date.
func retryAfter(value string, now time.Time) time.Duration {
	value = strings.TrimSpace(value)
	if value == "" {
		return 0
	}
	if seconds, err := strconv.Atoi(value); err == nil && seconds > 0 {
		return time.Duration(seconds) * time.Second
	}
	if at, err := http.ParseTime(value); err == nil && at.After(now) {
		return at.Sub(now)
	}
	return 0
}
