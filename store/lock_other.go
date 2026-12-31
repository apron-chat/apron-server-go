//go:build !unix && !windows

package store

import "os"

// lockFile does nothing on a system without file locks, such as wasm:
// Lock does not lock.
func lockFile(*os.File) error { return nil }
