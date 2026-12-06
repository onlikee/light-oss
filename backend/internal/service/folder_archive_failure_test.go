package service

import (
	"archive/zip"
	"bytes"
	"context"
	"errors"
	"io"
	"testing"

	"light-oss/backend/internal/config"
	"light-oss/backend/internal/model"
)

type archiveTestBlob struct {
	read   func([]byte) (int, error)
	closed bool
}

func (b *archiveTestBlob) Open(string) (io.ReadCloser, error) { return b, nil }
func (b *archiveTestBlob) Read(p []byte) (int, error)         { return b.read(p) }
func (b *archiveTestBlob) Close() error                       { b.closed = true; return nil }

func TestFolderArchiveRejectsIncompleteObjects(t *testing.T) {
	readFailure := errors.New("blob read failed")
	for _, tc := range []struct {
		name string
		err  error
	}{{"read failure", readFailure}, {"short blob", io.EOF}, {"canceled while reading", context.Canceled}} {
		t.Run(tc.name, func(t *testing.T) {
			ctx, cancel := context.WithCancel(context.Background())
			defer cancel()
			blob := &archiveTestBlob{}
			blob.read = func(p []byte) (int, error) {
				if tc.err == context.Canceled {
					cancel()
					blob.read = func([]byte) (int, error) {
						t.Fatal("read continued after cancellation")
						return 0, io.EOF
					}
					return copy(p, "x"), nil
				}
				return copy(p, "x"), tc.err
			}
			budget := newArchiveBudget(config.DefaultArchiveLimits())
			budget.reserve(1)
			archive := &FolderArchive{ctx: ctx, folderPath: "docs/", readers: []io.ReadCloser{blob}, objects: []model.Object{{ObjectKey: "docs/file.txt", Size: 2}}, budget: budget}
			var out bytes.Buffer
			err := archive.StreamTo(&out)
			if err == nil || (tc.err != io.EOF && !errors.Is(err, tc.err)) {
				t.Fatalf("unexpected stream result: %v", err)
			}
			if !blob.closed {
				t.Fatal("failed archive left its source open")
			}
			if _, err := zip.NewReader(bytes.NewReader(out.Bytes()), int64(out.Len())); err == nil {
				t.Fatal("failed archive was finalized")
			}
		})
	}
}
