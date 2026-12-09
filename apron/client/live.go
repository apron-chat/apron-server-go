package client

import (
	"context"
	"encoding/json/v2"
	"errors"
	"fmt"
	"io"
	"net/http"
	"slices"
	"strings"

	"github.com/apron-chat/apron-server-go/apron"
)

// LiveWriter writes the live text of a message's append or terminal embed
// (§4.8.5, §4.8.6) as it comes, such as an agent's answer as a model
// streams it, or a command's output: readers see each Write as it
// arrives. Close ends the text, which the server then keeps. Its methods
// are for one goroutine at a time.
type LiveWriter struct {
	// MessageID is the message's message_id.
	MessageID apron.LogID
	// EmbedID is the embed's embed_id.
	EmbedID string

	w    *io.PipeWriter
	done chan struct{}
	err  error
}

// ErrNoEmbed is the error of streaming to a server that reserved no write
// for the embed, as one without the capability embed:append or
// embed:terminal does (§4.8).
var ErrNoEmbed = errors.New("client: the server reserved no write for the embed")

// StreamAppend posts p with an append embed (§4.8.5), whose live text
// follows p's body as the LiveWriter writes it:
//
//	w, err := client.StreamAppend(ctx, conn, apron.MessageParams{RoomID: room, Body: apron.Body{Format: apron.Markdown}})
//	if err != nil {
//		return err
//	}
//	for chunk := range answer {
//		if _, err := io.WriteString(w, chunk); err != nil {
//			return err
//		}
//	}
//	return w.Close()
//
// conn is any connection: a *Conn writes with its HTTPClient, and another,
// such as a server.Local, with http.DefaultClient. ctx bounds the post
// and the whole write, through Close.
func StreamAppend(ctx context.Context, conn apron.Conn, p apron.MessageParams) (*LiveWriter, error) {
	return stream(ctx, conn, p, liveEmbed{Kind: "append"})
}

// StreamTerminal posts p with a terminal embed (§4.8.6), with the title,
// such as the command line, which may be "": its live text is a program's
// output, UTF-8 with the control functions a terminal takes, as
// StreamAppend writes it.
func StreamTerminal(ctx context.Context, conn apron.Conn, p apron.MessageParams, title string) (*LiveWriter, error) {
	return stream(ctx, conn, p, liveEmbed{Kind: "terminal", Title: title})
}

// liveEmbed is the embed a message reserves for live text.
type liveEmbed struct {
	Kind  string `json:"kind"`
	Title string `json:"title,omitempty"`
}

func stream(ctx context.Context, conn apron.Conn, p apron.MessageParams, embed liveEmbed) (*LiveWriter, error) {
	raw, err := json.Marshal(embed)
	if err != nil {
		return nil, err
	}
	// The caller's embeds of the same kind come before this one.
	before := 0
	for _, e := range p.Body.Embeds {
		var other liveEmbed
		if json.Unmarshal(e, &other) == nil && other.Kind == embed.Kind {
			before++
		}
	}
	p.Body.Embeds = append(slices.Clip(p.Body.Embeds), raw)
	result, err := conn.Call(ctx, "message", p)
	if err != nil {
		return nil, err
	}
	var posted apron.MessageResult
	if err := json.Unmarshal(result, &posted); err != nil {
		return nil, fmt.Errorf("client: message result: %w", err)
	}
	// The result lists the writes in request order (§4.8.3): this one's
	// is the last of its kind, once every embed of the kind has one.
	var writes []*apron.EmbedWrite
	for j := range posted.Embeds {
		if posted.Embeds[j].Kind == embed.Kind {
			writes = append(writes, &posted.Embeds[j])
		}
	}
	if len(writes) != before+1 || writes[before].WriteURL == "" {
		return nil, ErrNoEmbed
	}
	write := writes[before]
	httpClient := http.DefaultClient
	if c, ok := conn.(*Conn); ok && c.httpClient != nil {
		httpClient = c.httpClient
	}
	r, w := io.Pipe()
	req, err := http.NewRequestWithContext(ctx, http.MethodPut, write.WriteURL, r)
	if err != nil {
		return nil, err
	}
	lw := &LiveWriter{MessageID: posted.MessageID, EmbedID: write.EmbedID, w: w, done: make(chan struct{})}
	go func() {
		defer close(lw.done)
		lw.err = put(httpClient, req)
		// A write that ended early ends the LiveWriter's.
		r.CloseWithError(cmpErr(lw.err, io.ErrClosedPipe))
	}()
	return lw, nil
}

// put sends req, and returns why its write failed, if it did: the
// server's reason, for an error status (§4.8.3).
func put(httpClient *http.Client, req *http.Request) error {
	resp, err := httpClient.Do(req)
	if err != nil {
		return err
	}
	defer resp.Body.Close()
	if resp.StatusCode/100 == 2 {
		return nil
	}
	reason, _ := io.ReadAll(io.LimitReader(resp.Body, 1024))
	return fmt.Errorf("client: writing live text: %s: %s", resp.Status, strings.TrimSpace(string(reason)))
}

func cmpErr(err, otherwise error) error {
	if err != nil {
		return err
	}
	return otherwise
}

// Write appends b to the live text. Its error is why the write ended,
// once it has, such as a limit the server reached.
func (lw *LiveWriter) Write(b []byte) (int, error) {
	return lw.w.Write(b)
}

// Close ends the live text, and waits for the server to finish the
// write: its error is why it failed, if it did.
func (lw *LiveWriter) Close() error {
	lw.w.Close()
	<-lw.done
	return lw.err
}
