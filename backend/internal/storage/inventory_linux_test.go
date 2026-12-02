package storage

import (
	"context"
	"os"
	"path/filepath"
	"strings"
	"testing"

	"golang.org/x/sys/unix"
)

func TestDeepInventoryBoundsDirectoryDescriptors(t *testing.T) {
	root := t.TempDir()
	key := "objects/" + strings.Repeat("d/", 80) + "data"
	writeLocalStorageTestFile(t, root, key, "abc")
	visited := 0
	err := NewLocalStorage(root).VisitManaged(context.Background(), 1, func(page []ManagedObject) error {
		visited++
		if len(page) != 1 || page[0].Key != key {
			t.Fatalf("unexpected deep inventory: %+v", page)
		}
		fds, err := os.ReadDir("/proc/self/fd")
		if os.IsNotExist(err) {
			t.Skip("procfs unavailable")
		}
		if err != nil {
			return err
		}
		open := 0
		for _, fd := range fds {
			path, err := os.Readlink(filepath.Join("/proc/self/fd", fd.Name()))
			if err == nil && strings.HasPrefix(path, root+"/") {
				open++
			}
		}
		if open > 2 {
			t.Fatalf("80-deep inventory retained %d managed descriptors", open)
		}
		return nil
	})
	if err != nil || visited != 1 {
		t.Fatalf("visited=%d err=%v", visited, err)
	}
}

// Build and remove each component relative to its parent. The tree is valid
// even though passing the full key to a single pathname syscall fails.
func TestInventoryDirectoryBeyondPathMax(t *testing.T) {
	root := t.TempDir()
	parent, err := unix.Open(root, unix.O_RDONLY|unix.O_DIRECTORY|unix.O_CLOEXEC, 0)
	if err != nil {
		t.Fatal(err)
	}
	defer unix.Close(parent)
	var key string
	for len(key) <= unix.PathMax {
		component := strings.Repeat("d", 180)
		if key == "" {
			component = "objects"
		}
		if err := unix.Mkdirat(parent, component, 0700); err != nil {
			t.Fatal(err)
		}
		defer unix.Unlinkat(parent, component, unix.AT_REMOVEDIR)
		child, err := unix.Openat(parent, component, unix.O_RDONLY|unix.O_DIRECTORY|unix.O_CLOEXEC, 0)
		if err != nil {
			t.Fatal(err)
		}
		defer unix.Close(child)
		parent = child
		key = filepath.Join(key, component)
	}
	file, err := unix.Openat(parent, "payload", unix.O_CREAT|unix.O_WRONLY|unix.O_EXCL|unix.O_CLOEXEC, 0600)
	if err != nil {
		t.Fatal(err)
	}
	unix.Close(file)
	defer unix.Unlinkat(parent, "payload", 0)
	want := filepath.Join(key, "payload")
	var seen []string
	if err := NewLocalStorage(root).VisitManaged(context.Background(), 1, func(page []ManagedObject) error {
		for _, item := range page {
			seen = append(seen, item.Key)
		}
		return nil
	}); err != nil {
		t.Fatal(err)
	}
	if len(seen) != 1 || seen[0] != want {
		t.Fatalf("long-path payload missing or duplicated: visited %d entries", len(seen))
	}
}
