package storage

import (
	"context"
	"errors"
	"fmt"
	"io"
	"os"
	"path/filepath"
	"strings"
)

// ManagedObject describes a stored payload. Keys are opaque to reconciliation.
type ManagedObject struct {
	Key  string
	Size int64
}

func (s *LocalStorage) Inspect(ctx context.Context, key string) (size int64, exists bool, err error) {
	if err := ctx.Err(); err != nil {
		return 0, false, err
	}
	if hasTraversal(key) {
		return 0, false, fmt.Errorf("invalid storage path")
	}
	info, err := os.Lstat(filepath.Join(s.root, filepath.FromSlash(key)))
	if errors.Is(err, os.ErrNotExist) {
		return 0, false, nil
	}
	if err != nil {
		return 0, false, err
	}
	if !info.Mode().IsRegular() {
		return 0, false, fmt.Errorf("managed entry %q is not a regular file", key)
	}
	return info.Size(), true, nil
}

// VisitManaged streams regular payloads in pages of at most pageSize. The
// visitor consumes each page synchronously; its backing array may then be reused.
func (s *LocalStorage) VisitManaged(ctx context.Context, pageSize int, visit func([]ManagedObject) error) error {
	if pageSize <= 0 {
		return fmt.Errorf("managed inventory page size must be positive")
	}
	page := make([]ManagedObject, 0, pageSize)
	appendObject := func(object ManagedObject) error {
		page = append(page, object)
		if len(page) == pageSize {
			if err := visit(page); err != nil {
				return err
			}
			page = page[:0]
		}
		return nil
	}
	for _, namespace := range []string{"objects", "staging"} {
		if err := ctx.Err(); err != nil {
			return err
		}
		info, err := os.Lstat(filepath.Join(s.root, namespace))
		if errors.Is(err, os.ErrNotExist) {
			continue
		}
		if err != nil {
			return err
		}
		if !info.IsDir() {
			return fmt.Errorf("managed namespace %q is not a directory", namespace)
		}
		if err := s.visitDirectory(ctx, namespace, appendObject); err != nil {
			return err
		}
	}
	if err := ctx.Err(); err != nil {
		return err
	}
	if len(page) > 0 {
		return visit(page)
	}
	return nil
}

func (s *LocalStorage) visitDirectory(ctx context.Context, key string, visit func(ManagedObject) error) error {
	dir, err := os.Open(filepath.Join(s.root, filepath.FromSlash(key)))
	if err != nil {
		return err
	}
	defer dir.Close()
	for {
		// ReadDir(n) keeps a wide directory bounded as well as the output page.
		entries, readErr := dir.ReadDir(128)
		for _, entry := range entries {
			if err := ctx.Err(); err != nil {
				return err
			}
			child := key + "/" + entry.Name()
			if entry.IsDir() {
				if err := s.visitDirectory(ctx, child, visit); err != nil {
					return err
				}
				continue
			}
			if strings.HasPrefix(entry.Name(), readinessProbePrefix) {
				continue
			}
			info, err := entry.Info()
			if err != nil {
				return err
			}
			if !info.Mode().IsRegular() {
				return fmt.Errorf("managed entry %q is not a regular file", child)
			}
			if err := visit(ManagedObject{Key: child, Size: info.Size()}); err != nil {
				return err
			}
		}
		if readErr == io.EOF {
			return ctx.Err()
		}
		if readErr != nil {
			return readErr
		}
	}
}
