package integration_test

import (
	"context"
	"io"
	"strings"
	"testing"

	"light-oss/backend/internal/model"
	"light-oss/backend/internal/service"
)

func TestMySQLBatchOverwritePreservesDistinctObjectKeys(t *testing.T) {
	dsn := newIsolatedMySQLDatabase(t)
	if err := newMigrator(t, dsn).Up(); err != nil {
		t.Fatal(err)
	}
	db := openGorm(t, dsn)
	const bucket = "exact-keys"
	if err := db.Create(&model.Bucket{Name: bucket}).Error; err != nil {
		t.Fatal(err)
	}
	objects := newSharedFilesystemServiceGraph(t, db, t.TempDir()).objects
	ctx := context.Background()
	keys := []string{"Docs/Résumé", "docs/Résumé", "docs/Résume", "docs/Résume "}
	for _, overwrite := range []bool{false, true} {
		var items []service.UploadObjectBatchItemInput
		for _, key := range keys {
			items = append(items, service.UploadObjectBatchItemInput{
				RelativePath: key,
				Open: func() (io.ReadCloser, error) {
					return io.NopCloser(strings.NewReader(key)), nil
				},
			})
		}
		result, err := objects.UploadBatch(ctx, service.UploadObjectBatchInput{
			BucketName: bucket, AllowOverwrite: overwrite, Items: items,
		})
		if err != nil {
			t.Fatalf("upload batch (overwrite=%t): %v", overwrite, err)
		}
		if len(result.Items) != len(keys) {
			t.Fatalf("got %d uploaded objects, want %d", len(result.Items), len(keys))
		}
		for i, item := range result.Items {
			if item.ObjectKey != keys[i] {
				t.Fatalf("got item %d key %q, want %q", i, item.ObjectKey, keys[i])
			}
		}
	}
	if err := objects.DeleteFolder(ctx, bucket, "Docs/", true); err != nil {
		t.Fatalf("delete uppercase directory: %v", err)
	}
	for _, key := range keys[1:] {
		_, reader, err := objects.Open(ctx, bucket, key)
		if err != nil {
			t.Fatalf("open %q after deleting Docs/: %v", key, err)
		}
		data, err := io.ReadAll(reader)
		reader.Close()
		if err != nil || string(data) != key {
			t.Fatalf("read %q: data=%q err=%v", key, data, err)
		}
	}
}
