package storage

import (
	"errors"
	"os"
	"path/filepath"

	"golang.org/x/sys/unix"
)

func (s *LocalStorage) syncRootParent(dir, parent string) error {
	syncErr := s.syncDirectory(parent)
	var openErr *os.PathError
	if !errors.As(syncErr, &openErr) || openErr.Op != "open" || !errors.Is(openErr, unix.EACCES) {
		return syncErr
	}

	// A search-only parent cannot be opened for fsync. Sync its filesystem
	// through a readable directory on the same device. Usually this is the
	// child itself; at a mount boundary a higher ancestor may be needed.
	var parentStat unix.Stat_t
	if err := unix.Stat(parent, &parentStat); err != nil {
		return err
	}
	for path := dir; ; path = filepath.Dir(path) {
		f, err := os.Open(path)
		if err == nil {
			var stat unix.Stat_t
			if err := unix.Fstat(int(f.Fd()), &stat); err != nil {
				return errors.Join(err, f.Close())
			}
			if stat.Dev == parentStat.Dev {
				return errors.Join(unix.Syncfs(int(f.Fd())), f.Close())
			}
			if err := f.Close(); err != nil {
				return err
			}
		} else if !errors.Is(err, unix.EACCES) {
			return err
		}
		if path == filepath.Dir(path) {
			return syncErr
		}
	}
}
