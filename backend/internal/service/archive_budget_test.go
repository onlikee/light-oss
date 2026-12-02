package service

import (
	"context"
	"errors"
	"io"
	"strings"
	"syscall"
	"testing"
	"time"

	"light-oss/backend/internal/config"
	"light-oss/backend/internal/model"
	apperrors "light-oss/backend/internal/pkg/errors"
)

type archiveHandle struct {
	io.Reader
	closed chan struct{}
}

func (r *archiveHandle) Close() error {
	close(r.closed)
	return nil
}

func newArchiveTestService(t *testing.T, open objectOpenFunc, keys ...string) *ObjectService {
	t.Helper()
	ctx := context.Background()
	buckets, s, _ := newTestSiteServices(t)
	if err := buckets.Create(ctx, &model.Bucket{Name: "test"}); err != nil {
		t.Fatal(err)
	}
	for _, key := range keys {
		_, err := s.objectRepo.Create(ctx, &model.Object{BucketName: "test", ObjectKey: key, StoragePath: key, Size: 1, Visibility: model.VisibilityPrivate})
		if err != nil {
			t.Fatal(err)
		}
	}
	return NewObjectServiceWithArchiveLimits(s.gormDB, buckets, s.objectRepo, s.recycleRepo, open, s.blobs, config.ArchiveLimits{MaxEntries: 2, MaxOpenFiles: 2})
}

func TestArchiveAdmissionCountsMarkersAndReleasesOnCancellation(t *testing.T) {
	var handles []*archiveHandle
	objects := newArchiveTestService(t, func(path string) (io.ReadCloser, error) {
		if isFolderMarkerKey(path) {
			t.Fatalf("marker opened: %q", path)
		}
		h := &archiveHandle{Reader: strings.NewReader("a"), closed: make(chan struct{})}
		handles = append(handles, h)
		return h, nil
	}, "small/file", "small/"+folderMarkerFilename, "large/a", "large/b", "large/"+folderMarkerFilename)
	ctx := context.Background()
	expectRejection := func(folder string, status int, code string) {
		t.Helper()
		archive, err := objects.OpenFolderArchive(ctx, "test", folder)
		e := apperrors.From(err)
		if archive != nil || e == nil || e.Code != code || e.Status != status {
			t.Fatalf("archive=%v, rejection=%v", archive, err)
		}
	}
	expectRejection("large/", 413, "folder_archive_too_large")
	if len(handles) != 0 {
		t.Fatal("oversized archive opened a handle")
	}
	request, cancel := context.WithCancel(ctx)
	defer cancel()
	first, err := objects.OpenFolderArchive(request, "test", "small/")
	if err != nil {
		t.Fatal(err)
	}
	expectRejection("small/", 503, "folder_archive_busy")
	if len(handles) != 1 {
		t.Fatalf("opened %d handles", len(handles))
	}
	cancel()
	select {
	case <-handles[0].closed:
	case <-time.After(3 * time.Second):
		t.Fatal("abandoned request kept a pinned handle")
	}
	if err := first.Close(); err != nil {
		t.Fatal(err)
	}
	second, err := objects.OpenFolderArchive(ctx, "test", "small/")
	if err != nil {
		t.Fatalf("admission after cancellation: %v", err)
	}
	if err := second.StreamTo(io.Discard); err != nil {
		t.Fatal(err)
	}
	if err := second.Close(); err != nil {
		t.Fatal(err)
	}
	select {
	case <-handles[1].closed:
	default:
		t.Fatal("streamed handle not released")
	}
}

func TestArchivePartialPinReleasesHandlesAndCapacity(t *testing.T) {
	for _, tc := range []struct {
		name   string
		cause  error
		code   string
		status int
	}{
		{"disk failure", errors.New("disk failed"), "folder_archive_failed", 500},
		{"process descriptor limit", syscall.EMFILE, "folder_archive_busy", 503},
		{"system descriptor limit", syscall.ENFILE, "folder_archive_busy", 503},
	} {
		t.Run(tc.name, func(t *testing.T) {
			first := &archiveHandle{Reader: strings.NewReader("a"), closed: make(chan struct{})}
			objects := newArchiveTestService(t, func(path string) (io.ReadCloser, error) {
				if path == "docs/a" {
					return first, nil
				}
				return nil, tc.cause
			}, "docs/a", "docs/b")
			archive, err := objects.OpenFolderArchive(context.Background(), "test", "docs/")
			e := apperrors.From(err)
			if archive != nil || !errors.Is(err, tc.cause) || e.Code != tc.code || e.Status != tc.status {
				t.Fatalf("partially admitted archive=%v, err=%v", archive, err)
			}
			select {
			case <-first.closed:
			default:
				t.Fatal("earlier handle leaked on partial admission")
			}
			if objects.archiveBudget.reserved != 0 || objects.archiveBudget.preparing != 0 {
				t.Fatal("partial pin leaked admission capacity")
			}
		})
	}
}
