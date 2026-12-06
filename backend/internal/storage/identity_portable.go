//go:build !windows && !linux

package storage

import "os"

func installIdentity(candidate, target string) error {
	// Link makes the fully written inode visible in one no-replace operation.
	return os.Link(candidate, target)
}
