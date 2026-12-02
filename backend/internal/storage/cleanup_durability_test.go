package storage_test

import (
	"context"
	"errors"
	"os"
	"path/filepath"
	"testing"
	"time"

	"github.com/glebarez/sqlite"
	"go.uber.org/zap"
	"gorm.io/gorm"

	"light-oss/backend/internal/model"
	"light-oss/backend/internal/repository"
	"light-oss/backend/internal/service"
	"light-oss/backend/internal/storage"
)

func TestCleanupHoldsLedgerUntilUnlinkIsDurable(t *testing.T) {
	for _, reservation := range []bool{false, true} {
		name := "used bytes"
		if reservation {
			name = "reserved bytes"
		}
		t.Run(name, func(t *testing.T) {
			ctx := context.Background()
			root := t.TempDir()
			db, err := gorm.Open(sqlite.Open(filepath.Join(t.TempDir(), "ledger.sqlite")+"?_pragma=foreign_keys(1)"), &gorm.Config{})
			if err != nil {
				t.Fatal(err)
			}
			sqlDB, err := db.DB()
			if err != nil {
				t.Fatal(err)
			}
			t.Cleanup(func() { _ = sqlDB.Close() })
			if err := db.AutoMigrate(&model.SystemStorageQuota{}, &model.StorageBlob{}, &model.StorageCleanupJob{}); err != nil {
				t.Fatal(err)
			}
			const used = uint64(4)
			now := time.Now().UTC()
			blob := model.StorageBlob{ID: "blob", StoragePath: "objects/aa/bb/key", Status: model.StorageBlobStatusPendingDelete, Size: used}
			quota := model.SystemStorageQuota{ID: 1, MaxBytes: 100}
			key := blob.StoragePath
			if reservation {
				key = "staging/aa/bb/key"
				blob.StagingPath = &key
				quota.ReservedBytes = used
			} else {
				quota.UsedBytes = used
			}
			job := model.StorageCleanupJob{BlobID: blob.ID, StoragePath: blob.StoragePath, NextRetryAt: now}
			for _, row := range []any{&quota, &blob, &job} {
				if err := db.Create(row).Error; err != nil {
					t.Fatal(err)
				}
			}
			path := filepath.Join(root, filepath.FromSlash(key))
			parent := filepath.Dir(path)
			if err := os.MkdirAll(parent, 0o755); err != nil {
				t.Fatal(err)
			}
			if err := os.WriteFile(path, []byte("data"), 0o600); err != nil {
				t.Fatal(err)
			}
			repo := repository.NewStorageBlobRepository(db)
			store := storage.NewLocalStorage(root)
			worker := service.NewStorageCleanupWorker(zap.NewNop(), store, repo, time.Hour)
			failure := errors.New("injected directory sync failure")
			// The initial unlink succeeds. Subsequent attempts start with
			// ENOENT and must still synchronize both its parent and ancestors.
			for _, failedDir := range []string{parent, parent, filepath.Dir(parent), root} {
				store.FailDirectorySyncForTest(failedDir, failure)
				if err := worker.RunOnce(ctx, now); !errors.Is(err, failure) {
					t.Fatalf("expected sync failure for %s: %v", failedDir, err)
				}
				if _, err := os.Stat(path); !errors.Is(err, os.ErrNotExist) {
					t.Fatalf("object was not unlinked: %v", err)
				}
				if _, err := repo.FindByID(ctx, blob.ID); err != nil {
					t.Fatalf("ledger was released prematurely: %v", err)
				}
				var current model.SystemStorageQuota
				if err := db.First(&current, 1).Error; err != nil || current.UsedBytes != quota.UsedBytes || current.ReservedBytes != quota.ReservedBytes {
					t.Fatalf("quota changed before durable delete: %+v, %v", current, err)
				}
				var retry model.StorageCleanupJob
				if err := db.First(&retry, job.ID).Error; err != nil {
					t.Fatal(err)
				}
				now = retry.NextRetryAt.Add(time.Millisecond)
			}

			// A fresh worker and store may complete an interrupted cleanup.
			worker = service.NewStorageCleanupWorker(zap.NewNop(), storage.NewLocalStorage(root), repo, time.Hour)
			if err := worker.RunOnce(ctx, now); err != nil {
				t.Fatal(err)
			}
			if _, err := repo.FindByID(ctx, blob.ID); !errors.Is(err, gorm.ErrRecordNotFound) {
				t.Fatalf("unexpected ledger state after durable deletion: %v", err)
			}
			if count, err := repo.CleanupJobCount(ctx); err != nil || count != 0 {
				t.Fatalf("cleanup jobs after success: %d, %v", count, err)
			}
			var released model.SystemStorageQuota
			if err := db.First(&released, 1).Error; err != nil || released.UsedBytes != 0 || released.ReservedBytes != 0 {
				t.Fatalf("quota after durable retry: %+v, %v", released, err)
			}
		})
	}
}
