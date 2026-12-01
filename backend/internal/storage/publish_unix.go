//go:build !windows

package storage

import (
	"errors"
	"os"
)

func moveStagedFile(source, target string) error {
	return os.Rename(source, target)
}

func syncDirectory(path string) error {
	dir, err := os.Open(path)
	if err != nil {
		return err
	}
	return errors.Join(dir.Sync(), dir.Close())
}
