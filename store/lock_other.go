//go:build !unix

package store

import "os"

// lockFile does nothing on a system without flock: Lock does not lock.
func lockFile(*os.File) error { return nil }
