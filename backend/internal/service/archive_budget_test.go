package service

import (
	"context"
	"errors"
	"io"
	"io/fs"
	"strings"
	"sync"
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

func TestArchiveInterruptsActiveReadBeforeReleasingManifest(t *testing.T) {
	for _, tc := range []struct {
		name string
		want error
	}{{"cancel", context.Canceled}, {"close", fs.ErrClosed}} {
		t.Run(tc.name, func(t *testing.T) {
			entered := make(chan struct{})
			finish := make(chan struct{})
			unblock := sync.OnceFunc(func() { close(finish) })
			defer unblock()

			active := &archiveHandle{closed: make(chan struct{})}
			active.Reader = archiveReadFunc(func([]byte) (int, error) {
				close(entered)
				select {
				case <-active.closed:
				case <-finish: // Ensure the test can clean up after an assertion failure.
					return 0, io.ErrUnexpectedEOF
				}
				if tc.name == "close" {
					// Simulate a backend that takes time to unwind after Close.
					<-finish
				}
				return 0, fs.ErrClosed
			})
			pending := &archiveHandle{Reader: strings.NewReader("z"), closed: make(chan struct{})}
			objects := newArchiveTestService(t, func(path string) (io.ReadCloser, error) {
				if path == "docs/a" {
					return active, nil
				}
				return pending, nil
			}, "docs/a", "docs/z")
			ctx, cancel := context.WithCancel(context.Background())
			defer cancel()
			archive, err := objects.OpenFolderArchive(ctx, "test", "docs/")
			if err != nil {
				t.Fatal(err)
			}
			done := make(chan error, 1)
			go func() { done <- archive.StreamTo(io.Discard) }()
			select {
			case <-entered:
			case <-time.After(3 * time.Second):
				t.Fatal("archive did not start reading")
			}
			if tc.name == "cancel" {
				cancel()
			} else {
				go archive.Close()
			}
			for _, closed := range []chan struct{}{active.closed, pending.closed} {
				select {
				case <-closed:
				case <-time.After(3 * time.Second):
					t.Fatal("active stream prevented a pin from being closed")
				}
			}
			if tc.name == "close" {
				_, err := objects.OpenFolderArchive(context.Background(), "test", "docs/")
				if err == nil || apperrors.From(err).Code != "folder_archive_busy" {
					t.Fatalf("expected busy until the stream returns: %v", err)
				}
				if err := archive.Close(); err != nil {
					t.Fatal(err)
				}
				unblock()
			}
			select {
			case err := <-done:
				if !errors.Is(err, tc.want) {
					t.Fatalf("stream error = %v, want %v", err, tc.want)
				}
			case <-time.After(3 * time.Second):
				t.Fatal("stream did not finish")
			}
			if err := archive.Close(); err != nil {
				t.Fatal(err)
			}
			if budget := objects.archiveBudget; budget.reserved != 0 || budget.preparing != 0 {
				t.Fatalf("budget after close: %d reserved, %d preparing", budget.reserved, budget.preparing)
			}
		})
	}
}

type archiveReadFunc func([]byte) (int, error)

func (read archiveReadFunc) Read(p []byte) (int, error) { return read(p) }

func TestArchiveCancellationDuringPinning(t *testing.T) {
	first := &archiveHandle{Reader: strings.NewReader("a"), closed: make(chan struct{})}
	second := &archiveHandle{Reader: strings.NewReader("b"), closed: make(chan struct{})}
	opening := make(chan struct{})
	resume := make(chan struct{})
	finishOpen := sync.OnceFunc(func() { close(resume) })
	defer finishOpen()
	objects := newArchiveTestService(t, func(path string) (io.ReadCloser, error) {
		if path == "docs/a" {
			return first, nil
		}
		close(opening)
		<-resume
		return second, nil
	}, "docs/a", "docs/b")
	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()
	done := make(chan error, 1)
	go func() {
		_, err := objects.OpenFolderArchive(ctx, "test", "docs/")
		done <- err
	}()
	select {
	case <-opening:
	case <-time.After(3 * time.Second):
		t.Fatal("second open did not start")
	}
	cancel()
	select {
	case <-first.closed:
	case <-time.After(3 * time.Second):
		t.Fatal("pending Open retained an earlier pin")
	}
	budget := objects.archiveBudget
	budget.mu.Lock()
	reserved := budget.reserved
	budget.mu.Unlock()
	if reserved != 2 {
		t.Fatalf("opening manifest reserved %d slots, want 2", reserved)
	}
	finishOpen()
	select {
	case err := <-done:
		if !errors.Is(err, context.Canceled) {
			t.Fatalf("admission error = %v", err)
		}
	case <-time.After(3 * time.Second):
		t.Fatal("canceled admission did not return")
	}
	select {
	case <-second.closed:
	default:
		t.Fatal("late-opening handle was not closed")
	}
	if budget.reserved != 0 || budget.preparing != 0 {
		t.Fatal("canceled preparation retained admission capacity")
	}
}
