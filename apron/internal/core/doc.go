// Package core is the protocol plumbing (PROTOCOL.md §1) of package apron
// and the packages under it, chiefly apron/server: what a program needs of
// it, they export, such as apron.Marshal and server.MaxRequestIDBytes. It
// holds parsing a frame into a request, the deterministic JSON encoding,
// reading a log_id, lowercasing a host, cloning raw values, the liveness
// ping and pong, deduplication of retried requests, and a connection's
// runtime: its bounded write queue, writer, pinger, and in-order frame
// worker.
//
// It depends on the standard library and github.com/coder/websocket only,
// as every package under apron/ does (TestBoundary), since programs that
// embed them import it too.
package core
