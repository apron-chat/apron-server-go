package conformance

import (
	_ "embed"
	"fmt"
	"strings"
	"sync"

	"github.com/apron-chat/apron-server-go/apron/internal/jsonschema"
)

// schemaDocument is schema/apron.schema.json of the protocol repository,
// copied, as go:embed reaches no file outside the package's directory, and
// a copy of the module, such as the module cache's, has no testdata/apron
// submodule: TestSchemaCopy checks that it is the same as testdata/apron's,
// where there is one.
//
//go:embed apron.schema.json
var schemaDocument []byte

// frameSchema is schemaDocument compiled, which every frame from the
// server is checked against (core.shape.schema), as conform.py does.
var frameSchema = sync.OnceValue(func() *jsonschema.Schema {
	s, err := jsonschema.Compile(schemaDocument)
	if err != nil {
		panic("conformance: apron.schema.json: " + err.Error())
	}
	return s
})

// ValidateSchema checks a value decoded from JSON, such as with
// encoding/json into an any, against a definition of the protocol's schema
// (schema/apron.schema.json, of the version this package checks), such as
// "ServerFrame", "ServerNotification", or "PushRegisterResult", and
// returns each violation, none when it conforms or the schema has no such
// definition. A server's own tests use it for what the conformance checks
// do not reach, such as the bodies of its webhook calls (§4.9.4).
func ValidateSchema(value any, definition string) []string {
	var violations []string
	for _, e := range frameSchema().Validate(value, definition) {
		violations = append(violations, fmt.Sprintf("%s at %s: %s", definition, orRoot(e.Path), e.Message))
	}
	return violations
}

// checkSchema checks a frame against the schema: as a ServerFrame, and a
// reply's result as its method's result (<Method>Result), when the schema
// defines one. method is the method of the request a reply answers, or "".
func checkSchema(r *run, frame obj, method string) {
	s := frameSchema()
	label, ok := frame["method"]
	if !ok {
		label = "reply"
	}
	for _, e := range s.Validate(frame, "ServerFrame") {
		r.violate("schema", fmt.Sprintf("%v: ServerFrame at %s: %s", label, orRoot(e.Path), e.Message))
	}
	result, ok := frame["result"]
	if _, isNotification := frame["method"]; isNotification || !ok {
		return
	}
	name := resultName(method)
	for _, e := range s.Validate(result, name) {
		r.violate("schema", fmt.Sprintf("%s result: %s at %s: %s", method, name, orRoot(e.Path), e.Message))
	}
}

// resultName is the name of a method's result in the schema, such as
// RoomListResult for room_list.
func resultName(method string) string {
	var b strings.Builder
	for part := range strings.SplitSeq(method, "_") {
		if part != "" {
			b.WriteString(strings.ToUpper(part[:1]) + strings.ToLower(part[1:]))
		}
	}
	return b.String() + "Result"
}

func orRoot(path string) string {
	if path == "" {
		return "/"
	}
	return path
}
