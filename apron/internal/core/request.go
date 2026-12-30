package core

import (
	"bytes"
	"crypto/sha256"
	"encoding/json/jsontext"
	"encoding/json/v2"
	"errors"
	"io"
	"sync"
)

// Error codes of a frame that is not a valid request (§1.1).
const (
	codeParseError     = -32700
	codeInvalidRequest = -32600
	codeInvalidParams  = -32602
)

// ParseError is why a frame is not a valid request: a protocol error code
// and its message, which the caller turns into its error reply.
type ParseError struct {
	Code    int
	Message string
}

// InvalidParams reports whether the frame is a request whose params are
// not an object.
func (e *ParseError) InvalidParams() bool { return e.Code == codeInvalidParams }

// Request is a parsed frame.
type Request struct {
	Method string
	// ID is the request id, when HasID. The id of a notification-only
	// method is ignored (NotificationOnly).
	ID    string
	HasID bool
	// Params are the params as they arrived, {} when absent; Fields are
	// their members, in the order they arrived.
	Params jsontext.Value
	Fields []Field
}

// NotificationOnly are the methods clients send only as notifications
// (§1.1). A server may ignore the id of one and handle the frame as a
// notification, and both servers here do: nothing about it is answered.
var NotificationOnly = map[string]bool{"ping": true, "activity": true}

// MaxRequestIDBytes bounds a request id, which is kept for deduplication
// (§1.2).
const MaxRequestIDBytes = 256

// ParseRequest parses a frame (§1.1). On failure the Request still has the
// method and id it could read, so that the caller can tell whether and how
// to answer.
func ParseRequest(payload []byte) (Request, *ParseError) {
	// One pass for a well-formed request, whose decoder checks the JSON
	// as it reads it; a frame it refuses is told apart afterwards.
	if req, ok := parseWellFormed(payload); ok {
		return req, nil
	}
	if !jsontext.Value(payload).IsValid() {
		return Request{}, &ParseError{codeParseError, "Parse error"}
	}
	return parseAny(payload)
}

// parseAny parses a valid frame, whatever it holds.
func parseAny(payload []byte) (Request, *ParseError) {
	var object map[string]jsontext.Value
	if err := json.Unmarshal(payload, &object); err != nil || object == nil {
		return Request{}, &ParseError{codeInvalidRequest, "Invalid request"}
	}

	// method comes first: the id of a notification method is ignored,
	// whatever it is.
	var req Request
	rawMethod, hasMethod := object["method"]
	methodOK := hasMethod && json.Unmarshal(rawMethod, &req.Method) == nil && req.Method != ""
	if !methodOK {
		req.Method = ""
	}
	if rawID, ok := object["id"]; ok && !NotificationOnly[req.Method] {
		req.HasID = true
		if bytes.Equal(bytes.TrimSpace(rawID), []byte("null")) || json.Unmarshal(rawID, &req.ID) != nil {
			req.HasID = false
			return req, &ParseError{codeInvalidRequest, "Request id must be a string"}
		}
	}
	if !methodOK {
		return req, &ParseError{codeInvalidRequest, "Invalid request"}
	}

	req.Params = jsontext.Value("{}")
	if raw, ok := object["params"]; ok {
		fields, isObject := Members(raw)
		if !isObject {
			return req, &ParseError{codeInvalidParams, "Params must be an object"}
		}
		req.Params, req.Fields = raw, fields
	}
	return req, nil
}

// Fingerprint identifies a request for deduplication (§1.2): a hash of its
// method and params, whatever the order of their object keys, and however
// their strings and numbers are written, as RFC 8785 canonicalizes them,
// but for integers, which are kept exact rather than read as float64, so
// that two past 2^53 that a float64 cannot tell apart are told apart.
// ext.remote.name is no part of it: a link's request carries it as its
// user's name now (ext:remote), which a resend may carry newer.
func Fingerprint(method string, params jsontext.Value) [32]byte {
	// One buffer holds the method, a NUL, and the params, canonicalized
	// in place.
	buf := make([]byte, 0, len(method)+1+len(params))
	buf = append(append(buf, method...), 0)
	canonical := jsontext.Value(append(buf[len(buf):], params...))
	if canonical.Canonicalize(jsontext.CanonicalizeRawInts(false)) != nil {
		canonical = append(canonical[:0], params...)
	} else {
		canonical = withoutRemoteName(canonical)
	}
	return sha256.Sum256(append(buf, canonical...))
}

// withoutRemoteName is canonical params without ext.remote.name, if they
// have it, cut out of them in place, and as they are otherwise. They stay
// canonical: their members are written without whitespace or escapes in
// their names, and in order, which a member's removal keeps.
func withoutRemoteName(canonical jsontext.Value) jsontext.Value {
	if !bytes.Contains(canonical, []byte(`"remote"`)) || !bytes.Contains(canonical, []byte(`"name"`)) {
		return canonical
	}
	var start, end int64
	found := DecodeInPlace(canonical, func(dec *jsontext.Decoder) bool {
		for _, name := range [...]string{"ext", "remote"} {
			if !enterMember(dec, name, nil) {
				return false
			}
		}
		if !enterMember(dec, "name", &start) {
			return false
		}
		if dec.SkipValue() != nil {
			return false
		}
		end = dec.InputOffset()
		return true
	})
	if !found {
		return canonical
	}
	// The member, and the comma that parts it from the next one, or else
	// from the one before.
	switch {
	case canonical[end] == ',':
		end++
	case canonical[start-1] == ',':
		start--
	}
	return append(canonical[:start], canonical[end:]...)
}

// enterMember reads the start of the object at dec, and its members up to
// the one of name, before whose value it leaves dec, and reports whether
// there is one; at, if not nil, is set to the offset of its name.
func enterMember(dec *jsontext.Decoder, name string, at *int64) bool {
	if dec.PeekKind() != '{' {
		return false
	}
	if _, err := dec.ReadToken(); err != nil {
		return false
	}
	for dec.PeekKind() == '"' {
		quoted, err := dec.ReadValue()
		if err != nil {
			return false
		}
		if len(quoted) == len(name)+2 && string(quoted[1:len(quoted)-1]) == name {
			if at != nil {
				*at = dec.InputOffset() - int64(len(quoted))
			}
			return true
		}
		if dec.SkipValue() != nil {
			return false
		}
	}
	return false
}

// decoders are the decoders parseWellFormed reads frames with, each
// reading one in place (jsontext.NewDecoder of a bytes.Buffer), so that
// what it returns of the frame are parts of it, not copies.
var decoders = sync.Pool{New: func() any { return new(frameDecoder) }}

// frameDecoder is a decoder, and the buffer of the frame it reads.
type frameDecoder struct {
	jsontext.Decoder
	frame bytes.Buffer
}

// noInput is what a decoder in the pool reads, so that it keeps no frame.
var noInput = new(bytes.Buffer)

// inPlace returns a pooled decoder of payload, which reads it in place,
// for release once done.
func inPlace(payload []byte) *frameDecoder {
	fd := decoders.Get().(*frameDecoder)
	fd.frame = *bytes.NewBuffer(payload)
	fd.Reset(&fd.frame)
	return fd
}

func release(fd *frameDecoder) {
	fd.Reset(noInput)
	fd.frame = bytes.Buffer{}
	decoders.Put(fd)
}

// DecodeInPlace runs read with a pooled decoder of payload, which reads it
// in place: what it returns of payload (ReadValue) are parts of it, valid
// as long as payload is, and the decoder is not kept past read. It
// returns what read does.
func DecodeInPlace(payload []byte, read func(dec *jsontext.Decoder) bool) bool {
	fd := inPlace(payload)
	defer release(fd)
	return read(&fd.Decoder)
}

// Part returns the value dec read last (ReadValue) as the part of
// payload it is, its capacity clipped, for a decoder of DecodeInPlace.
func Part(dec *jsontext.Decoder, payload []byte, value jsontext.Value) jsontext.Value {
	end := dec.InputOffset()
	return jsontext.Value(payload[end-int64(len(value)) : end : end])
}

// parseWellFormed parses a valid frame that is a well-formed request, or
// notification, as ParseRequest does, but in one pass, as most frames
// are: a JSON object with a method, an id that is a string, if any, and
// params that are an object, if any. For any other frame it reports
// false, and ParseRequest tells what is wrong with it.
//
// The request's Params, and its Fields' values, are parts of payload,
// which the caller keeps as it is (Transport.Read).
func parseWellFormed(payload []byte) (req Request, ok bool) {
	if jsontext.Value(payload).Kind() != '{' {
		return Request{}, false
	}
	fd := inPlace(payload)
	defer release(fd)
	dec := &fd.Decoder
	if _, err := dec.ReadToken(); err != nil {
		return Request{}, false
	}
	var rawID jsontext.Value
	for dec.PeekKind() != '}' {
		name, err := dec.ReadValue()
		if err != nil {
			return Request{}, false
		}
		switch unquotedName(name) {
		case "method":
			raw, err := dec.ReadValue()
			if err != nil || raw.Kind() != '"' {
				return Request{}, false
			}
			if req.Method = methodName(raw); req.Method == "" {
				return Request{}, false
			}
		case "id":
			if rawID, err = dec.ReadValue(); err != nil {
				return Request{}, false
			}
		case "params":
			if dec.PeekKind() != '{' {
				return Request{}, false
			}
			if req.Params, req.Fields, ok = members(dec, payload); !ok {
				return Request{}, false
			}
		default:
			if dec.SkipValue() != nil {
				return Request{}, false
			}
		}
	}
	// The object ends the frame: nothing follows it.
	if _, err := dec.ReadToken(); err != nil {
		return Request{}, false
	}
	if _, err := dec.ReadToken(); err != io.EOF || req.Method == "" {
		return Request{}, false
	}
	if rawID != nil && !NotificationOnly[req.Method] {
		if rawID.Kind() != '"' || json.Unmarshal(rawID, &req.ID) != nil {
			return Request{}, false
		}
		req.HasID = true
	}
	if req.Params == nil {
		req.Params = jsontext.Value("{}")
	}
	return req, true
}

// members reads the object dec is at, a part of payload, and returns it,
// and its members, each a part of payload too.
func members(dec *jsontext.Decoder, payload []byte) (object jsontext.Value, fields []Field, ok bool) {
	if _, err := dec.ReadToken(); err != nil {
		return nil, nil, false
	}
	start := dec.InputOffset() - 1
	if fields, ok = readMembers(dec, payload); !ok {
		return nil, nil, false
	}
	end := dec.InputOffset()
	return jsontext.Value(payload[start:end:end]), fields, true
}

// A Field is a member of a JSON object, such as a request's params: its
// name, unquoted, and its value, as it arrived.
type Field struct {
	Name  string
	Value jsontext.Value
}

// Members returns the members of a JSON object, their values as parts of
// it, and their names as strings of their own: the object is kept as it
// is, and its values read with it. It reports false for a value that is not an
// object, null included, or not valid JSON.
func Members(object jsontext.Value) ([]Field, bool) {
	if object.Kind() != '{' {
		return nil, false
	}
	var fields []Field
	ok := DecodeInPlace(object, func(dec *jsontext.Decoder) bool {
		if _, err := dec.ReadToken(); err != nil {
			return false
		}
		var ok bool
		if fields, ok = readMembers(dec, object); !ok {
			return false
		}
		_, err := dec.ReadToken()
		return err == io.EOF
	})
	return fields, ok
}

// readMembers reads the members of the object dec is in, after its '{',
// to its '}', which it reads too, as parts of payload, the decoder's.
func readMembers(dec *jsontext.Decoder, payload []byte) ([]Field, bool) {
	fields := make([]Field, 0, 4)
	for dec.PeekKind() != '}' {
		name, err := dec.ReadValue()
		if err != nil {
			return nil, false
		}
		name = Part(dec, payload, name)
		value, err := dec.ReadValue()
		if err != nil {
			return nil, false
		}
		fields = append(fields, Field{Name: memberName(name), Value: Part(dec, payload, value)})
	}
	if _, err := dec.ReadToken(); err != nil {
		return nil, false
	}
	return fields, true
}

// memberName returns a member's name, quoted as it arrived, unquoted, as
// a string of its own: one kept, such as a map's key, keeps neither the
// frame it was read from nor what changes it.
func memberName(quoted jsontext.Value) string {
	if bytes.IndexByte(quoted, '\\') < 0 {
		return string(quoted[1 : len(quoted)-1])
	}
	name, err := jsontext.AppendUnquote(nil, quoted)
	if err != nil {
		return ""
	}
	return string(name)
}

// unquotedName returns a member's name of a request's envelope, quoted as
// it arrived, unquoted when it is one a request has, and else "".
func unquotedName(quoted jsontext.Value) string {
	switch string(quoted) {
	case `"method"`:
		return "method"
	case `"id"`:
		return "id"
	case `"params"`:
		return "params"
	}
	if bytes.IndexByte(quoted, '\\') < 0 {
		return ""
	}
	name, err := jsontext.AppendUnquote(nil, quoted)
	if err != nil {
		return ""
	}
	return unquotedName(jsontext.Value(`"` + string(name) + `"`))
}

// methodName returns a method's name, quoted as it arrived, unquoted: one
// of the protocol's without allocating.
func methodName(quoted jsontext.Value) string {
	if bytes.IndexByte(quoted, '\\') < 0 {
		switch name := quoted[1 : len(quoted)-1]; string(name) {
		case "message":
			return "message"
		case "history":
			return "history"
		case "me":
			return "me"
		case "auth":
			return "auth"
		case "ping":
			return "ping"
		case "activity":
			return "activity"
		case "status":
			return "status"
		case "reactions":
			return "reactions"
		case "command":
			return "command"
		case "room_list":
			return "room_list"
		case "room_join":
			return "room_join"
		case "room_leave":
			return "room_leave"
		case "room_set":
			return "room_set"
		case "user":
			return "user"
		case "server":
			return "server"
		case "room_update":
			return "room_update"
		case "pong":
			return "pong"
		default:
			return string(name)
		}
	}
	var name string
	if json.Unmarshal(quoted, &name) != nil {
		return ""
	}
	return name
}

// ParseReply reads a reply as a Server writes one, in place, without
// decoding it whole: {"id":...,"result":...}, or {"error":...,"id":...},
// with an id of plain characters, which it returns unquoted, and its
// result or error, an object, as parts of payload. It reports false for
// any other frame, which its caller decodes whole, to tell what it is.
func ParseReply(payload []byte) (id []byte, result, rawError jsontext.Value, ok bool) {
	ok = DecodeInPlace(payload, func(dec *jsontext.Decoder) bool {
		if tok, err := dec.ReadToken(); err != nil || tok.Kind() != '{' {
			return false
		}
		var rawID jsontext.Value
		for dec.PeekKind() != '}' {
			name, err := dec.ReadValue()
			if err != nil {
				return false
			}
			value, err := dec.ReadValue()
			if err != nil {
				return false
			}
			switch string(name) {
			case `"id"`:
				rawID = value
			case `"result"`:
				result = Part(dec, payload, value)
			case `"error"`:
				rawError = Part(dec, payload, value)
			default:
				return false
			}
		}
		if rawID.Kind() != '"' || bytes.IndexByte(rawID, '\\') >= 0 || rawError != nil && rawError.Kind() != '{' {
			return false
		}
		id = rawID[1 : len(rawID)-1]
		return true
	})
	if !ok {
		return nil, nil, nil, false
	}
	return id, result, rawError, true
}

// Head is what a frame's members say of it, as decoding them into a
// struct of a string Method and raw values would: a member present is
// not nil, null too; each value is part of the frame.
type Head struct {
	Method                    string
	ID, Params, Result, Error jsontext.Value
}

// errNotObject is the error of a frame that is not a JSON object.
var errNotObject = errors.New("apron: a frame is a JSON object")

// ReadHead reads a frame's head in place, without copying its values: an
// error for a frame that is not valid JSON, not an object, or whose method
// is neither a string nor null, as decoding it would refuse.
func ReadHead(payload []byte) (h Head, err error) {
	ok := DecodeInPlace(payload, func(dec *jsontext.Decoder) bool {
		tok, e := dec.ReadToken()
		if e != nil || tok.Kind() != '{' {
			if e == nil {
				e = errNotObject
			}
			err = e
			return false
		}
		for dec.PeekKind() != '}' {
			name, e := dec.ReadValue()
			if e != nil {
				err = e
				return false
			}
			value, e := dec.ReadValue()
			if e != nil {
				err = e
				return false
			}
			value = Part(dec, payload, value)
			switch headMember(name) {
			case "method":
				switch value.Kind() {
				case 'n':
					h.Method = ""
				case '"':
					h.Method = methodName(value)
				default:
					err = errors.New("apron: a frame's method is a string")
					return false
				}
			case "id":
				h.ID = value
			case "params":
				h.Params = value
			case "result":
				h.Result = value
			case "error":
				h.Error = value
			}
		}
		if _, e := dec.ReadToken(); e != nil {
			err = e
			return false
		}
		if _, e := dec.ReadToken(); e != io.EOF {
			err = errors.New("apron: a frame is one JSON value")
			return false
		}
		return true
	})
	if !ok {
		if err == nil {
			err = errNotObject
		}
		return Head{}, err
	}
	return h, nil
}

// headMember returns a frame member's name, quoted as it arrived,
// unquoted when it is one Head has, and else "".
func headMember(quoted jsontext.Value) string {
	switch string(quoted) {
	case `"method"`:
		return "method"
	case `"id"`:
		return "id"
	case `"params"`:
		return "params"
	case `"result"`:
		return "result"
	case `"error"`:
		return "error"
	}
	if bytes.IndexByte(quoted, '\\') < 0 {
		return ""
	}
	name, err := jsontext.AppendUnquote(nil, quoted)
	if err != nil {
		return ""
	}
	return headMember(jsontext.Value(`"` + string(name) + `"`))
}
