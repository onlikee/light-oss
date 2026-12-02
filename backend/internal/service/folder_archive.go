package service

import (
	"archive/zip"
	"context"
	"errors"
	"fmt"
	"io"
	"io/fs"
	"math"
	"net/http"
	"path"
	"strings"
	"sync"
	"syscall"

	"light-oss/backend/internal/model"
	apperrors "light-oss/backend/internal/pkg/errors"
	"light-oss/backend/internal/repository"
)

// FolderArchive owns immutable handles acquired before any HTTP success
// response. StreamTo consumes the archive once. Close abandons it without
// streaming; both paths release all remaining handles and admission capacity.
type FolderArchive struct {
	Filename   string
	ctx        context.Context
	folderPath string
	objects    []model.Object
	readers    []io.ReadCloser
	budget     *archiveBudget
	mu         sync.Mutex
	stopCancel func() bool
	closed     bool
}

func (a *FolderArchive) StreamTo(w io.Writer) (err error) {
	a.mu.Lock()
	defer a.mu.Unlock()
	if a.closed {
		if err := a.ctx.Err(); err != nil {
			return err
		}
		return fs.ErrClosed
	}
	defer func() { err = errors.Join(err, a.closeLocked()) }()
	return a.writeTo(w)
}

func (a *FolderArchive) Close() error {
	a.mu.Lock()
	defer a.mu.Unlock()
	return a.closeLocked()
}

func (a *FolderArchive) closeLocked() error {
	if a.closed {
		return nil
	}
	a.closed = true
	if a.stopCancel != nil {
		a.stopCancel()
	}
	var closeErr error
	for _, reader := range a.readers {
		if reader != nil {
			closeErr = errors.Join(closeErr, reader.Close())
		}
	}
	a.budget.release(len(a.objects))
	a.objects = nil
	a.readers = nil
	return closeErr
}

func (s *ObjectService) OpenFolderArchive(
	ctx context.Context,
	bucketName string,
	folderPath string,
) (*FolderArchive, error) {
	if err := ValidateBucketName(bucketName); err != nil {
		return nil, err
	}
	if err := ValidateFolderPath(folderPath); err != nil {
		return nil, err
	}
	budget := s.archiveBudget
	if !budget.beginPreparation() {
		return nil, archiveBusy(nil)
	}
	defer budget.endPreparation()
	if err := s.ensureBucketExists(ctx, bucketName); err != nil {
		return nil, err
	}

	maxEntries := budget.limits.MaxEntries
	objects, err := s.objectRepo.ListArchiveEntries(ctx, bucketName, folderPath, maxEntries+1)
	if err != nil {
		return nil, apperrors.Wrap(500, "folder_archive_failed", "failed to prepare folder archive", err)
	}
	if len(objects) == 0 {
		return nil, apperrors.New(http.StatusNotFound, "folder_not_found", "folder not found")
	}
	if len(objects) > maxEntries {
		return nil, apperrors.New(http.StatusRequestEntityTooLarge, "folder_archive_too_large", "folder exceeds the archive entry limit")
	}
	if !budget.reserve(len(objects)) {
		return nil, archiveBusy(nil)
	}
	archive := &FolderArchive{
		Filename:   folderArchiveFilename(folderArchiveRootName(folderPath)),
		ctx:        ctx,
		folderPath: folderPath,
		objects:    objects,
		readers:    make([]io.ReadCloser, len(objects)),
		budget:     budget,
	}
	admitted := false
	defer func() {
		if !admitted {
			_ = archive.Close()
		}
	}()
	for index, object := range objects {
		if err := ctx.Err(); err != nil {
			return nil, err
		}
		if isFolderMarkerKey(object.ObjectKey) {
			continue
		}
		if object.Size < 0 {
			return nil, apperrors.New(http.StatusInternalServerError, "folder_archive_failed", "archive object has an invalid size")
		}
		reader, err := s.openArchiveEntry(ctx, object)
		if err != nil {
			return nil, err
		}
		archive.readers[index] = reader
	}
	if err := ctx.Err(); err != nil {
		return nil, err
	}
	// The caller owns Close, and request cancellation also retires an
	// admitted snapshot if the HTTP handler has not started streaming yet.
	archive.mu.Lock()
	archive.stopCancel = context.AfterFunc(ctx, func() { _ = archive.Close() })
	archive.mu.Unlock()
	admitted = true
	return archive, nil
}

func archiveBusy(cause error) error {
	return apperrors.Wrap(http.StatusServiceUnavailable, "folder_archive_busy", "archive capacity is busy; retry the download", cause)
}

func (s *ObjectService) openArchiveEntry(ctx context.Context, object model.Object) (io.ReadCloser, error) {
	reader, err := s.storage.Open(object.StoragePath)
	if err == nil {
		return reader, nil
	}
	if errors.Is(err, syscall.EMFILE) || errors.Is(err, syscall.ENFILE) {
		return nil, archiveBusy(err)
	}
	if errors.Is(err, fs.ErrNotExist) {
		current, lookupErr := s.objectRepo.FindActive(ctx, object.BucketName, object.ObjectKey)
		if errors.Is(lookupErr, repository.ErrNotFound) || (lookupErr == nil && current.StoragePath != object.StoragePath) {
			return nil, apperrors.New(http.StatusConflict, "folder_archive_changed", "folder changed before download; retry the archive")
		}
		if lookupErr != nil {
			return nil, apperrors.Wrap(500, "folder_archive_failed", "failed to check folder archive object", lookupErr)
		}
	}
	return nil, apperrors.Wrap(500, "folder_archive_failed", "failed to open folder archive object", err)
}

func (a *FolderArchive) writeTo(w io.Writer) error {
	ctx, folderPath := a.ctx, a.folderPath
	rootName := folderArchiveRootName(folderPath)
	zipWriter := zip.NewWriter(w)
	directories := map[string]struct{}{}

	if err := writeFolderArchiveDirectory(zipWriter, directories, rootName+"/"); err != nil {
		return apperrors.Wrap(500, "folder_archive_failed", "failed to write folder archive", err)
	}

	for index, object := range a.objects {
		if err := ctx.Err(); err != nil {
			return err
		}

		relativePath := strings.TrimPrefix(object.ObjectKey, folderPath)
		if relativePath == "" {
			continue
		}

		if isFolderMarkerKey(object.ObjectKey) {
			directoryName := folderArchiveDirectoryName(rootName, relativePath)
			if directoryName == "" {
				continue
			}

			if err := writeFolderArchiveDirectory(zipWriter, directories, directoryName); err != nil {
				return apperrors.Wrap(500, "folder_archive_failed", "failed to write folder archive", err)
			}
			continue
		}

		fileHeader := &zip.FileHeader{
			Name:   path.Join(rootName, relativePath),
			Method: zip.Deflate,
		}
		fileHeader.SetModTime(object.UpdatedAt)

		entryWriter, err := zipWriter.CreateHeader(fileHeader)
		if err != nil {
			return apperrors.Wrap(500, "folder_archive_failed", "failed to write folder archive", err)
		}

		reader := a.readers[index]
		var source io.Reader = archiveObjectReader{ctx: ctx, reader: reader}
		if object.Size < math.MaxInt64 {
			source = io.LimitReader(source, object.Size+1)
		}
		size, copyErr := io.Copy(entryWriter, source)
		closeErr := reader.Close()
		a.readers[index] = nil
		if copyErr != nil {
			return apperrors.Wrap(500, "folder_archive_failed", "failed to stream folder archive object", copyErr)
		}
		if size != object.Size {
			return apperrors.Wrap(500, "folder_archive_failed", "archive object size changed", fmt.Errorf("expected %d bytes, read %d", object.Size, size))
		}
		if closeErr != nil {
			return apperrors.Wrap(500, "folder_archive_failed", "failed to close folder archive object", closeErr)
		}
	}

	if err := ctx.Err(); err != nil {
		return err
	}
	// Close writes the central directory and marks the ZIP complete. Only do
	// this after every object has been read and verified.
	if err := zipWriter.Close(); err != nil {
		return apperrors.Wrap(500, "folder_archive_failed", "failed to finalize folder archive", err)
	}

	return nil
}

type archiveObjectReader struct {
	ctx    context.Context
	reader io.Reader
}

func (r archiveObjectReader) Read(p []byte) (int, error) {
	if err := r.ctx.Err(); err != nil {
		return 0, err
	}
	return r.reader.Read(p)
}

func writeFolderArchiveDirectory(
	zipWriter *zip.Writer,
	directories map[string]struct{},
	name string,
) error {
	if _, exists := directories[name]; exists {
		return nil
	}

	header := &zip.FileHeader{
		Name:   name,
		Method: zip.Store,
	}
	if _, err := zipWriter.CreateHeader(header); err != nil {
		return err
	}

	directories[name] = struct{}{}
	return nil
}

func folderArchiveRootName(folderPath string) string {
	return path.Base(strings.TrimSuffix(folderPath, "/"))
}

func folderArchiveFilename(rootName string) string {
	return SanitizeOriginalFilename(rootName + ".zip")
}

func folderArchiveDirectoryName(rootName string, relativePath string) string {
	if relativePath == folderMarkerFilename {
		return ""
	}

	directoryPath := strings.TrimSuffix(relativePath, folderMarkerFilename)
	directoryPath = strings.TrimSuffix(directoryPath, "/")
	if directoryPath == "" {
		return ""
	}

	return path.Join(rootName, directoryPath) + "/"
}
