- When a change touches the web client's side (tests/interop, `make dev-web`/`make run`, or what a client sees), check apron-web for commits past the `.apron-web` pin and move the pin in the same PR (DEVELOPMENT.md).

Patterns that keep bugs we hit from coming back:

- Act only if still current: an async completion, deferred cleanup, or refusal acts only if the instance it started with is still the current one (`CompareAndDelete`, `if m[id] == c`, carrying the token or connection along). Deterministic ids make an instance that returns under the same id common.
- Re-check at commit: after any wait between a check and a write, check again at the write, or make the two one atomic step (`LoadOrStore`).
- One entry path: a new way into request handling goes through the one pipeline (`processFrame`, as a link's requests do through `Local.relay`), never a parallel copy of its steps, which drifts.
- One key constructor per kind of key: a storage key, request id, or dedup scope is built by one function that takes every field it is told apart by (as `aprond/federation/keys.go`), and a request id derives from the same struct as its key; pin stored formats in a test.
- Allowlists, never denylists, for what a remote party can send (methods, fields, ext).
- Tests assert end state rather than the order events arrive in, and scripts that pipe test output `set -o pipefail`.
