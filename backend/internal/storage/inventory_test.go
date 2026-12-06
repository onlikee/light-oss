package storage

import (
	"context"
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"testing"
)

func TestManagedInventoryAbortsBeforeNextPage(t *testing.T) {
	root := t.TempDir()
	for i := 0; i < 140; i++ {
		writeLocalStorageTestFile(t, root, fmt.Sprintf("objects/a/%03d", i), "data")
	}
	store := NewLocalStorage(root)
	stop := errors.New("end page")
	calls := 0
	err := store.VisitManaged(context.Background(), 9, func(objects []ManagedObject) error {
		calls++
		if len(objects) != 9 {
			t.Fatalf("page length = %d", len(objects))
		}
		return stop
	})
	if !errors.Is(err, stop) || calls != 1 {
		t.Fatalf("visitor calls = %d, err = %v", calls, err)
	}
}

func TestManagedInventoryRejectsNonPayload(t *testing.T) {
	root := t.TempDir()
	writeLocalStorageTestFile(t, root, "objects/file", "abc")
	store := NewLocalStorage(root)
	ctx := context.Background()
	if size, exists, err := store.Inspect(ctx, "objects/file"); err != nil || !exists || size != 3 {
		t.Fatalf("inspect payload: size=%d, exists=%t, err=%v", size, exists, err)
	}
	if _, exists, err := store.Inspect(ctx, "objects/absent"); err != nil || exists {
		t.Fatalf("inspect absent object: exists=%t, err=%v", exists, err)
	}
	link := filepath.Join(root, "objects", "link")
	if err := os.Symlink(filepath.Join(root, "objects", "file"), link); err != nil {
		t.Skipf("symlinks unavailable: %v", err)
	}
	if _, _, err := store.Inspect(ctx, "objects/link"); err == nil {
		t.Fatal("symbolic link reported as payload")
	}
	if err := store.VisitManaged(ctx, 1, func([]ManagedObject) error { return nil }); err == nil {
		t.Fatal("inventory reported success with a symbolic link")
	}
}
