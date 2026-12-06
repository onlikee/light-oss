package storage

import (
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"strings"

	"golang.org/x/sys/unix"
)

// A directory from the worklist may have been replaced. Resolve each managed
// component against its parent handle; O_NOFOLLOW applies to the final component.
func openInventoryDirectory(root, key string) (*os.File, error) {
	fd, err := unix.Open(root, unix.O_PATH|unix.O_DIRECTORY|unix.O_CLOEXEC, 0)
	if err != nil {
		return nil, &os.PathError{Op: "open", Path: root, Err: err}
	}
	// Fall back to per-component lookup if openat2 is unavailable or the
	// complete path exceeds Linux's per-syscall pathname limit.
	how := unix.OpenHow{Flags: unix.O_RDONLY | unix.O_DIRECTORY | unix.O_CLOEXEC, Resolve: unix.RESOLVE_NO_SYMLINKS | unix.RESOLVE_BENEATH}
	next, openErr := unix.Openat2(fd, key, &how)
	if openErr == nil {
		unix.Close(fd)
		return os.NewFile(uintptr(next), filepath.Join(root, key)), nil
	}
	if !errors.Is(openErr, unix.ENOSYS) && !errors.Is(openErr, unix.EINVAL) &&
		!errors.Is(openErr, unix.EPERM) && !errors.Is(openErr, unix.ENAMETOOLONG) {
		unix.Close(fd)
		return nil, &os.PathError{Op: "openat2", Path: key, Err: openErr}
	}
	for remaining := key; remaining != ""; {
		component, rest, _ := strings.Cut(remaining, "/")
		remaining = rest
		flags := unix.O_PATH
		if rest == "" {
			flags = unix.O_RDONLY
		}
		next, err := unix.Openat(fd, component, flags|unix.O_DIRECTORY|unix.O_NOFOLLOW|unix.O_CLOEXEC, 0)
		unix.Close(fd)
		if err != nil {
			return nil, &os.PathError{Op: "openat", Path: key, Err: err}
		}
		fd = next
	}
	return os.NewFile(uintptr(fd), filepath.Join(root, key)), nil
}

func inventoryFileSize(dir *os.File, entry os.DirEntry) (int64, error) {
	var stat unix.Stat_t
	if err := unix.Fstatat(int(dir.Fd()), entry.Name(), &stat, unix.AT_SYMLINK_NOFOLLOW); err != nil {
		return 0, &os.PathError{Op: "fstatat", Path: filepath.Join(dir.Name(), entry.Name()), Err: err}
	}
	if stat.Mode&unix.S_IFMT != unix.S_IFREG {
		return 0, fmt.Errorf("managed entry %q is not a regular file", filepath.Join(dir.Name(), entry.Name()))
	}
	return stat.Size, nil
}
