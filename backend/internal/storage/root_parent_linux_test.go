package storage

import (
	"errors"
	"os"
	"path/filepath"
	"testing"

	"golang.org/x/sys/unix"
)

func TestLocalRootRetriesOnlyParentOpenPermissionFailure(t *testing.T) {
	for _, op := range []string{"open", "sync"} {
		t.Run(op, func(t *testing.T) {
			parent := t.TempDir()
			root := filepath.Join(parent, "root")
			store := NewLocalStorage(root)
			denied := &os.PathError{Op: op, Path: parent, Err: unix.EACCES}
			store.FailDirectorySyncForTest(parent, denied)
			err := store.EnsureRoot()
			if op == "open" && err != nil {
				t.Fatalf("failed to persist new root via its filesystem: %v", err)
			}
			if op == "sync" && !errors.Is(err, denied) {
				t.Fatalf("parent sync failure = %v, want %v", err, denied)
			}
			if _, err := os.Stat(filepath.Join(root, storageIdentityFilename)); !os.IsNotExist(err) {
				t.Fatalf("unexpected identity before binding: %v", err)
			}
		})
	}
}
