package storage

import (
	"bytes"
	"context"
	"crypto/sha256"
	"encoding/hex"
	"fmt"
	"io"
	"os"
	"path/filepath"
	"strings"
	"time"

	"github.com/google/uuid"
)

type StoredFile struct {
	RelativePath string
	Size         int64
	ETag         string
}

type LocalStorage struct {
	root          string
	syncDirectory func(string) error
}

type ManagedFileInfo struct {
	RelativePath string
	Size         int64
	ModifiedAt   time.Time
}

const readinessProbePrefix = ".readiness-"
const storageIdentityFilename = ".storage-id"

func NewLocalStorage(root string) *LocalStorage {
	return &LocalStorage{root: filepath.Clean(root), syncDirectory: syncDirectory}
}

// EnsureRoot provisions the configured local storage root before it can be
// bound to the database. Shared filesystem mounts are provisioned externally.
func (s *LocalStorage) EnsureRoot() error {
	root, err := filepath.Abs(s.root)
	if err != nil {
		return err
	}
	return s.ensureRootDirectory(root)
}

func (s *LocalStorage) ensureRootDirectory(dir string) error {
	parent := filepath.Dir(dir)
	info, err := os.Stat(dir)
	switch {
	case err == nil:
		if !info.IsDir() {
			return fmt.Errorf("storage root component is not a directory: %s", dir)
		}
	case os.IsNotExist(err) && dir != parent:
		// Persist each newly created component before creating descendants.
		// If interrupted here, a later run syncs the visible component's
		// parent even when it no longer needs to mkdir that component.
		if err := s.ensureRootDirectory(parent); err != nil {
			return err
		}
		if err := os.Mkdir(dir, 0o755); err != nil {
			if !os.IsExist(err) {
				return err
			}
			// Another initializer created this component concurrently.
			info, err := os.Stat(dir)
			if err != nil {
				return err
			}
			if !info.IsDir() {
				return fmt.Errorf("storage root component is not a directory: %s", dir)
			}
		}
	default:
		return err
	}
	if dir != parent {
		if err := s.syncDirectory(parent); err != nil {
			return fmt.Errorf("sync storage root parent %s: %w", parent, err)
		}
	}
	return nil
}

func (s *LocalStorage) Stage(
	ctx context.Context,
	stagingPath string,
	reader io.Reader,
	beforeWrite func(int64) error,
) (*StoredFile, error) {
	if hasTraversal(stagingPath) {
		return nil, fmt.Errorf("invalid storage path")
	}

	absPath := filepath.Join(s.root, filepath.FromSlash(stagingPath))
	if err := os.MkdirAll(filepath.Dir(absPath), 0o755); err != nil {
		return nil, err
	}

	file, err := os.OpenFile(absPath, os.O_WRONLY|os.O_CREATE|os.O_EXCL, 0o600)
	if err != nil {
		return nil, err
	}

	hasher := sha256.New()
	buffer := make([]byte, 128*1024)
	var size int64
	for {
		if err := ctx.Err(); err != nil {
			_ = file.Close()
			_ = os.Remove(absPath)
			return nil, err
		}

		n, readErr := reader.Read(buffer)
		if n > 0 {
			if beforeWrite != nil {
				if err := beforeWrite(size + int64(n)); err != nil {
					_ = file.Close()
					_ = os.Remove(absPath)
					return nil, err
				}
			}

			written, writeErr := file.Write(buffer[:n])
			if written > 0 {
				_, _ = hasher.Write(buffer[:written])
				size += int64(written)
			}
			if writeErr != nil {
				_ = file.Close()
				_ = os.Remove(absPath)
				return nil, writeErr
			}
			if written != n {
				_ = file.Close()
				_ = os.Remove(absPath)
				return nil, io.ErrShortWrite
			}
		}
		if readErr != nil {
			if readErr == io.EOF {
				break
			}
			_ = file.Close()
			_ = os.Remove(absPath)
			return nil, readErr
		}
	}

	if err := file.Sync(); err != nil {
		_ = file.Close()
		_ = os.Remove(absPath)
		return nil, err
	}
	if err := file.Close(); err != nil {
		_ = os.Remove(absPath)
		return nil, err
	}

	return &StoredFile{
		RelativePath: stagingPath,
		Size:         size,
		ETag:         hex.EncodeToString(hasher.Sum(nil)),
	}, nil
}

func (s *LocalStorage) Commit(stagingPath string, finalPath string) error {
	if hasTraversal(stagingPath) || hasTraversal(finalPath) {
		return fmt.Errorf("invalid storage path")
	}

	stagingAbsPath := filepath.Join(s.root, filepath.FromSlash(stagingPath))
	finalAbsPath := filepath.Join(s.root, filepath.FromSlash(finalPath))
	if stagingAbsPath == finalAbsPath {
		return fmt.Errorf("staging and final paths must differ")
	}
	info, err := os.Stat(finalAbsPath)
	switch {
	case err == nil:
		if !info.Mode().IsRegular() {
			return fmt.Errorf("final path is not a regular file: %s", finalAbsPath)
		}
		if err := os.Remove(stagingAbsPath); err != nil && !os.IsNotExist(err) {
			return err
		}
	case os.IsNotExist(err):
		if err := os.MkdirAll(filepath.Dir(finalAbsPath), 0o755); err != nil {
			return err
		}
		if err := moveStagedFile(stagingAbsPath, finalAbsPath); err != nil {
			// Another instance may already have committed this staging file.
			if !os.IsNotExist(err) {
				return err
			}
			if info, statErr := os.Stat(finalAbsPath); statErr != nil || !info.Mode().IsRegular() {
				return err
			}
		}
	default:
		return err
	}

	// Stage synced the file. The rename and newly created shard directories
	// have their own directory entries, which must reach storage before the
	// caller commits metadata. Repeat these syncs on an idempotent retry.
	for relativeDir := filepath.Dir(filepath.FromSlash(finalPath)); ; relativeDir = filepath.Dir(relativeDir) {
		dir := filepath.Join(s.root, relativeDir)
		if err := s.syncDirectory(dir); err != nil {
			return fmt.Errorf("sync published object directory %s: %w", dir, err)
		}
		if relativeDir == "." {
			break
		}
	}
	if filepath.Dir(stagingAbsPath) != filepath.Dir(finalAbsPath) {
		return s.syncAfterRemoval(stagingPath)
	}
	return nil
}

func (s *LocalStorage) Open(relativePath string) (io.ReadCloser, error) {
	if hasTraversal(relativePath) {
		return nil, fmt.Errorf("invalid storage path")
	}

	return os.Open(filepath.Join(s.root, filepath.FromSlash(relativePath)))
}

func (s *LocalStorage) Delete(relativePath string) error {
	if hasTraversal(relativePath) {
		return fmt.Errorf("invalid storage path")
	}

	err := os.Remove(filepath.Join(s.root, filepath.FromSlash(relativePath)))
	if err != nil && !os.IsNotExist(err) {
		return err
	}
	return s.syncAfterRemoval(relativePath)
}

// Even ENOENT can follow an unlink that was visible but not yet durable.
// Persist the remaining directory chain so a removed/replaced shard cannot
// reappear after the cleanup worker has released the ledger and quota.
func (s *LocalStorage) syncAfterRemoval(relativePath string) error {
	for dir := filepath.Dir(filepath.FromSlash(relativePath)); ; dir = filepath.Dir(dir) {
		path := filepath.Join(s.root, dir)
		err := s.syncDirectory(path)
		if err != nil && (dir == "." || !os.IsNotExist(err)) {
			return fmt.Errorf("sync directory after removal %s: %w", path, err)
		}
		if dir == "." {
			return nil
		}
	}
}

func (s *LocalStorage) Stat(relativePath string) (os.FileInfo, error) {
	if hasTraversal(relativePath) {
		return nil, fmt.Errorf("invalid storage path")
	}

	return os.Stat(filepath.Join(s.root, filepath.FromSlash(relativePath)))
}

func (s *LocalStorage) CheckReady(ctx context.Context) error {
	if err := ctx.Err(); err != nil {
		return err
	}

	info, err := os.Stat(s.root)
	if err != nil {
		return err
	}
	if !info.IsDir() {
		return fmt.Errorf("storage root is not a directory")
	}

	probe, err := os.CreateTemp(s.root, ".readiness-*")
	if err != nil {
		return err
	}
	probePath := probe.Name()
	committedPath := probePath + ".committed"
	defer func() {
		_ = os.Remove(probePath)
		_ = os.Remove(committedPath)
	}()
	probeContents := []byte("light-oss-readiness")
	if _, err := probe.Write(probeContents); err != nil {
		_ = probe.Close()
		return err
	}
	if err := probe.Sync(); err != nil {
		_ = probe.Close()
		return err
	}
	if err := probe.Close(); err != nil {
		return err
	}
	if err := os.Rename(probePath, committedPath); err != nil {
		return err
	}
	contents, err := os.ReadFile(committedPath)
	if err != nil {
		return err
	}
	if !bytes.Equal(contents, probeContents) {
		return fmt.Errorf("storage readiness probe contents changed after rename")
	}
	if err := os.Remove(committedPath); err != nil {
		return err
	}

	return ctx.Err()
}

func (s *LocalStorage) Identity(ctx context.Context) (string, error) {
	if err := ctx.Err(); err != nil {
		return "", err
	}

	identityPath := filepath.Join(s.root, storageIdentityFilename)
	readIdentity := func() (string, error) {
		contents, err := os.ReadFile(identityPath)
		if err != nil {
			return "", err
		}
		identity := strings.TrimSpace(string(contents))
		if _, err := uuid.Parse(identity); err != nil {
			return "", fmt.Errorf("storage identity is invalid: %w", err)
		}
		// A concurrent initializer may have published the name just before
		// reading it here, or lost power before syncing the root directory.
		if err := s.syncDirectory(s.root); err != nil {
			return "", fmt.Errorf("sync storage identity directory: %w", err)
		}
		return identity, ctx.Err()
	}

	identity, err := readIdentity()
	if !os.IsNotExist(err) {
		return identity, err
	}

	// The final name must never expose an empty or partial UUID. Publish a
	// complete candidate without replacement, and always read the winner.
	file, err := os.CreateTemp(s.root, ".storage-id-*")
	if err != nil {
		return "", err
	}
	defer func() { _ = os.Remove(file.Name()) }()
	if _, err := io.WriteString(file, uuid.NewString()+"\n"); err != nil {
		_ = file.Close()
		return "", err
	}
	if err := file.Sync(); err != nil {
		_ = file.Close()
		return "", err
	}
	if err := file.Close(); err != nil {
		return "", err
	}
	if err := installIdentity(file.Name(), identityPath); err != nil && !os.IsExist(err) {
		return "", fmt.Errorf("publish storage identity: %w", err)
	}
	return readIdentity()
}

func (s *LocalStorage) WalkManaged(ctx context.Context) ([]ManagedFileInfo, error) {
	files := make([]ManagedFileInfo, 0)
	for _, namespace := range []string{"objects", "staging"} {
		namespaceRoot := filepath.Join(s.root, namespace)
		err := filepath.WalkDir(namespaceRoot, func(path string, entry os.DirEntry, walkErr error) error {
			if walkErr != nil {
				if os.IsNotExist(walkErr) && path == namespaceRoot {
					return filepath.SkipDir
				}
				return walkErr
			}
			if err := ctx.Err(); err != nil {
				return err
			}
			if entry.IsDir() {
				return nil
			}
			if strings.HasPrefix(entry.Name(), readinessProbePrefix) {
				return nil
			}

			info, err := entry.Info()
			if err != nil {
				return err
			}
			relativePath, err := filepath.Rel(s.root, path)
			if err != nil {
				return err
			}
			files = append(files, ManagedFileInfo{
				RelativePath: filepath.ToSlash(relativePath),
				Size:         info.Size(),
				ModifiedAt:   info.ModTime(),
			})
			return nil
		})
		if err != nil {
			return nil, err
		}
	}

	return files, nil
}

func hasTraversal(relativePath string) bool {
	cleaned := filepath.Clean(relativePath)
	return cleaned == "." || !filepath.IsLocal(cleaned)
}

func NewManagedPath(namespace string, extension string) string {
	fileID := strings.ReplaceAll(uuid.NewString(), "-", "")
	return filepath.ToSlash(filepath.Join(namespace, fileID[0:2], fileID[2:4], fileID+extension))
}
