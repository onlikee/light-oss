package main

import (
	"context"
	"errors"
	"os"
	"path/filepath"
	"testing"

	"light-oss/backend/internal/config"
)

func TestLocalStartupBelowSearchOnlyParent(t *testing.T) {
	parent := t.TempDir()
	root := filepath.Join(parent, "provisioned")
	if err := os.Mkdir(root, 0o700); err != nil {
		t.Fatal(err)
	}
	if err := os.Chmod(parent, 0o111); err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() {
		if err := os.Chmod(parent, 0o700); err != nil {
			t.Error(err)
		}
	})
	if _, err := os.ReadDir(parent); err == nil {
		t.Skip("process can read a search-only directory")
	} else if !errors.Is(err, os.ErrPermission) {
		t.Fatal(err)
	}

	cfg := config.Config{StorageMode: config.StorageModeLocal, StorageRoot: root}
	var firstID string
	for i := 0; i < 2; i++ {
		deps, err := newRuntimeStorageDependencies(cfg)
		if err != nil {
			t.Fatalf("startup %d: %v", i+1, err)
		}
		id, err := deps.identity.Identity(context.Background())
		if err != nil {
			t.Fatal(err)
		}
		if i == 0 {
			firstID = id
		} else if id != firstID {
			t.Fatalf("identity changed from %q to %q", firstID, id)
		}
		if err := deps.readiness.CheckReady(context.Background()); err != nil {
			t.Fatal(err)
		}
	}
}
