//go:build windows

package harness

import "os"

// Windows temp directories are per user already.
func ownedByMe(os.FileInfo) bool { return true }
