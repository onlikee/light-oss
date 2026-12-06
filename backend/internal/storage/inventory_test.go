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

func TestInventoryWideTreeSpillsAndCleansUp(t *testing.T) {
	root := t.TempDir()
	// Exercise a temp directory on the managed volume itself.
	temp := filepath.Join(root, "objects", "temp")
	if err := os.MkdirAll(temp, 0755); err != nil {
		t.Fatal(err)
	}
	for _, variable := range []string{"TMPDIR", "TMP", "TEMP"} {
		t.Setenv(variable, temp)
	}
	const count = 2*inventoryDirectoryBatch + 5
	for i := 0; i < count; i++ {
		writeLocalStorageTestFile(t, root, fmt.Sprintf("objects/group-%d/payload", i), "abc")
	}
	store := NewLocalStorage(root)
	for _, cancelEarly := range []bool{true, false} {
		ctx, cancel := context.WithCancel(context.Background())
		seen := map[string]bool{}
		err := store.VisitManaged(ctx, 7, func(page []ManagedObject) error {
			if len(page) == 0 || len(page) > 7 {
				t.Fatalf("invalid inventory page size %d", len(page))
			}
			for _, item := range page {
				if seen[item.Key] || item.Size != 3 {
					t.Fatalf("invalid inventory entry %+v", item)
				}
				seen[item.Key] = true
			}
			if cancelEarly {
				cancel()
			}
			return nil
		})
		cancel()
		if cancelEarly {
			if !errors.Is(err, context.Canceled) || len(seen) != 7 {
				t.Fatalf("canceled inventory: keys=%d err=%v", len(seen), err)
			}
		} else if err != nil || len(seen) != count {
			t.Fatalf("full inventory: keys=%d err=%v", len(seen), err)
		}
		entries, err := os.ReadDir(temp)
		if err != nil || len(entries) != 0 {
			t.Fatalf("inventory left temporary files: %v, %v", entries, err)
		}
	}
}

func TestInventoryRejectsReplacedDirectory(t *testing.T) {
	root := t.TempDir()
	target := filepath.Join(root, "objects", "target")
	writeLocalStorageTestFile(t, root, "objects/target/inside", "inside")
	writeLocalStorageTestFile(t, root, "objects/trigger", "trigger")
	outside := t.TempDir()
	writeLocalStorageTestFile(t, outside, "outside", "outside")
	// Test symlink availability before replacing anything.
	probe := filepath.Join(root, "symlink-test")
	if err := os.Symlink(outside, probe); err != nil {
		t.Skipf("directory symlinks unavailable: %v", err)
	}
	err := NewLocalStorage(root).VisitManaged(context.Background(), 1, func(page []ManagedObject) error {
		if page[0].Key != "objects/trigger" {
			t.Fatalf("unexpected member after directory replacement: %q", page[0].Key)
		}
		if err := os.Rename(target, filepath.Join(root, "moved-target")); err != nil {
			return err
		}
		return os.Symlink(outside, target)
	})
	if err == nil {
		t.Fatal("directory link accepted by inventory")
	}
}
