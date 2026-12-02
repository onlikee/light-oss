package storage

import (
	"fmt"
	"os"
	"path/filepath"
	"strings"

	"golang.org/x/sys/windows"
)

func installIdentity(candidate, target string) error {
	return moveWriteThrough(candidate, target, windows.MOVEFILE_WRITE_THROUGH)
}

func moveStagedFile(source, target string) error {
	return moveWriteThrough(source, target, windows.MOVEFILE_WRITE_THROUGH|windows.MOVEFILE_REPLACE_EXISTING)
}

func moveWriteThrough(source, target string, flags uint32) error {
	from, err := windowsMovePath(source)
	if err != nil {
		return err
	}
	to, err := windowsMovePath(target)
	if err != nil {
		return err
	}
	if err := windows.MoveFileEx(from, to, flags); err != nil {
		return &os.LinkError{Op: "MoveFileEx", Old: source, New: target, Err: err}
	}
	return nil
}

// MoveFileEx is called directly, so give long paths the extended form the
// standard library uses when opening the same files, including UNC shares.
func windowsMovePath(path string) (*uint16, error) {
	absolute, err := filepath.Abs(path)
	if err != nil {
		return nil, err
	}
	if len(absolute) >= 248 && !strings.HasPrefix(absolute, `\\?\`) && !strings.HasPrefix(absolute, `\\.\`) {
		if strings.HasPrefix(absolute, `\\`) {
			absolute = `\\?\UNC\` + absolute[2:]
		} else {
			absolute = `\\?\` + absolute
		}
	}
	return windows.UTF16PtrFromString(absolute)
}

// Windows provides write-through moves instead of POSIX directory fsync.
// Check reachability here as well, so an unavailable root cannot be mistaken
// for a successful cleanup of a missing object.
func syncDirectory(path string) error {
	info, err := os.Stat(path)
	if err != nil {
		return err
	}
	if !info.IsDir() {
		return fmt.Errorf("not a directory: %s", path)
	}
	return nil
}
