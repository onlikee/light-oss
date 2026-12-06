package storage

import (
	"context"
	"errors"
	"os"
	"path/filepath"
	"slices"
	"testing"
)

// Expose the existing filesystem failure seam to the external-package test
// that drives the real cleanup worker and database.
func (s *LocalStorage) FailDirectorySyncForTest(dir string, failure error) {
	s.syncDirectory = func(path string) error {
		if path == dir {
			return failure
		}
		return syncDirectory(path)
	}
}

func TestLocalStorageDeletePersistsMissingAncestor(t *testing.T) {
	root := t.TempDir()
	store := NewLocalStorage(root)
	const key = "objects/aa/bb/key.bin"
	writeLocalStorageTestFile(t, root, key, "x")
	if err := os.RemoveAll(filepath.Join(root, "objects", "aa")); err != nil {
		t.Fatal(err)
	}
	var synced []string
	store.syncDirectory = func(path string) error {
		err := syncDirectory(path)
		if err == nil {
			synced = append(synced, path)
		}
		return err
	}
	if err := store.Delete(key); err != nil {
		t.Fatalf("recheck vanished shard: %v", err)
	}
	if !slices.Equal(synced, []string{filepath.Join(root, "objects"), root}) {
		t.Fatalf("successfully synced %v", synced)
	}
	if err := os.RemoveAll(root); err != nil {
		t.Fatal(err)
	}
	if err := store.Delete(key); !errors.Is(err, os.ErrNotExist) {
		t.Fatalf("missing storage root reported as successful deletion: %v", err)
	}
}

func TestLocalRootCreationIsDurableAcrossRetries(t *testing.T) {
	for _, failurePoint := range []string{".", "first", "first/second"} {
		t.Run(failurePoint, func(t *testing.T) {
			base := t.TempDir()
			root := filepath.Join(base, "first", "second", "root")
			store := NewLocalStorage(root)
			parent := filepath.Join(base, filepath.FromSlash(failurePoint))
			failure := errors.New("parent fsync failed")
			store.FailDirectorySyncForTest(parent, failure)
			if err := store.EnsureRoot(); !errors.Is(err, failure) {
				t.Fatalf("directory creation did not report sync failure: %v", err)
			}
			if parent != filepath.Dir(root) {
				if _, err := os.Stat(root); !os.IsNotExist(err) {
					t.Fatalf("created descendants of an unpersisted component: %v", err)
				}
			}

			var seen []string
			restarted := NewLocalStorage(root)
			restarted.syncDirectory = func(dir string) error {
				seen = append(seen, dir)
				return syncDirectory(dir)
			}
			if err := restarted.EnsureRoot(); err != nil {
				t.Fatal(err)
			}
			if !slices.Contains(seen, parent) {
				t.Fatalf("retry omitted failed directory %s: %v", parent, seen)
			}
			if info, err := os.Stat(root); err != nil || !info.IsDir() {
				t.Fatalf("storage root is unavailable: %v", err)
			}
		})
	}
}

func TestInitializedLocalRootUsesValidatedIdentityOnRestart(t *testing.T) {
	root := filepath.Join(t.TempDir(), "root")
	store := NewLocalStorage(root)
	if err := store.EnsureRoot(); err != nil {
		t.Fatal(err)
	}
	identity, err := store.Identity(context.Background())
	if err != nil {
		t.Fatal(err)
	}

	restarted := NewLocalStorage(root)
	restarted.FailDirectorySyncForTest(filepath.Dir(root), errors.New("parent opened after initialization"))
	if err := restarted.EnsureRoot(); err != nil {
		t.Fatal(err)
	}
	if got, err := restarted.Identity(context.Background()); err != nil || got != identity {
		t.Fatalf("identity after restart = %q, %v", got, err)
	}
	if err := os.WriteFile(filepath.Join(root, storageIdentityFilename), []byte("incomplete"), 0o600); err != nil {
		t.Fatal(err)
	}
	if err := restarted.EnsureRoot(); err == nil {
		t.Fatal("accepted an invalid storage identity")
	}
}
