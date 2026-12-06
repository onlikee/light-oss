//go:build !linux

package storage

import (
	"fmt"
	"os"
	"path/filepath"
	"strings"
)

func openInventoryDirectory(root, key string) (*os.File, error) {
	path := root
	var info os.FileInfo
	var err error
	for _, component := range strings.Split(key, "/") {
		path = filepath.Join(path, component)
		info, err = os.Lstat(path)
		if err != nil {
			return nil, err
		}
		if !info.IsDir() {
			return nil, fmt.Errorf("managed path %q is not a directory", path)
		}
	}
	dir, err := os.Open(path)
	if err != nil {
		return nil, err
	}
	opened, err := dir.Stat()
	if err != nil || !os.SameFile(info, opened) {
		dir.Close()
		if err != nil {
			return nil, err
		}
		return nil, fmt.Errorf("managed directory %q changed while opening", path)
	}
	return dir, nil
}

func inventoryFileSize(_ *os.File, entry os.DirEntry) (int64, error) {
	info, err := entry.Info()
	if err != nil {
		return 0, err
	}
	if !info.Mode().IsRegular() {
		return 0, fmt.Errorf("managed entry %q is not a regular file", entry.Name())
	}
	return info.Size(), nil
}
