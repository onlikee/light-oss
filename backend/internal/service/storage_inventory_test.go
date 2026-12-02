package service

import (
	"context"
	"errors"
	"fmt"
	"testing"
	"time"

	"go.uber.org/zap"
	"gorm.io/gorm"

	"light-oss/backend/internal/model"
	"light-oss/backend/internal/storage"
)

// This backend exposes only object sizes and continuation pages. Keys need
// neither a file path nor a namespace understood by the reconciliation service.
type pagedInventory struct {
	count         int
	pages         int
	unavailableAt int
	cancelAt      int
	cancel        context.CancelFunc
	err           error
}

func (*pagedInventory) Identity(context.Context) (string, error) {
	return "11111111-1111-4111-8111-111111111111", nil
}

func (*pagedInventory) Inspect(ctx context.Context, key string) (int64, bool, error) {
	return 1, true, ctx.Err()
}

func (s *pagedInventory) VisitManaged(ctx context.Context, pageSize int, visit func([]storage.ManagedObject) error) error {
	for offset := 0; offset < s.count; offset += pageSize {
		s.pages++
		if s.pages == s.unavailableAt {
			return s.err
		}
		if s.pages == s.cancelAt {
			s.cancel()
		}
		if err := ctx.Err(); err != nil {
			return err
		}
		page := make([]storage.ManagedObject, 0, pageSize)
		for i := offset; i < min(offset+pageSize, s.count); i++ {
			page = append(page, storage.ManagedObject{Key: fmt.Sprintf("opaque:%04d", i), Size: 1})
		}
		if err := visit(page); err != nil {
			return err
		}
	}
	return nil
}

func TestReconcilePagesRemoteInventoryAndLedger(t *testing.T) {
	const total = inventoryPageSize*2 + 1
	db, blobs := newStorageLifecycleTestDB(t, total)
	store := &pagedInventory{count: total}
	now := time.Now().UTC()
	ensureReconciliationBucket(t, db, now)
	var ledger []model.StorageBlob
	var metadata []model.Object
	for i := 0; i < total; i++ {
		key := fmt.Sprintf("opaque:%04d", i)
		ledger = append(ledger, model.StorageBlob{ID: key, StoragePath: key, Size: 1, RefCount: 1, Status: model.StorageBlobStatusActive})
		metadata = append(metadata, model.Object{BucketName: "reconciliation", ObjectKey: key, StoragePath: key, Size: 1})
	}
	if err := db.CreateInBatches(&ledger, 100).Error; err != nil {
		t.Fatal(err)
	}
	if err := db.CreateInBatches(&metadata, 100).Error; err != nil {
		t.Fatal(err)
	}
	setCleanupTestQuota(t, db, total, 0)
	var ledgerPages int
	if err := db.Callback().Query().After("gorm:query").Register("test:inventory_page_size", func(tx *gorm.DB) {
		if rows, ok := tx.Statement.Dest.(*[]model.StorageBlob); ok && len(tx.Statement.Selects) == 4 {
			ledgerPages++
			if len(*rows) > inventoryPageSize {
				t.Errorf("physical inspection loaded %d ledger rows at once", len(*rows))
			}
		}
	}); err != nil {
		t.Fatal(err)
	}
	r := NewStorageReconciler(zap.NewNop(), store, blobs, time.Hour)
	report, err := r.Reconcile(context.Background())
	if err != nil || report.TrackedBlobs != total || report.RegisteredOrphans != 0 || store.pages != 3 || ledgerPages != 3 {
		t.Fatalf("report=%+v, remote pages=%d, ledger pages=%d, err=%v", report, store.pages, ledgerPages, err)
	}

	for _, failure := range []string{"backend", "canceled"} {
		t.Run(failure, func(t *testing.T) {
			store.pages = 0
			store.err = errors.New("remote inventory unavailable")
			wantErr := store.err
			ctx, cancel := context.WithCancel(context.Background())
			defer cancel()
			if failure == "backend" {
				store.unavailableAt = 2
			} else {
				store.unavailableAt = 0
				store.cancelAt, store.cancel = 2, cancel
				wantErr = context.Canceled
			}
			if _, err := r.Reconcile(ctx); !errors.Is(err, wantErr) {
				t.Fatalf("reconcile error = %v, want %v", err, wantErr)
			}
			if quota := loadStorageLifecycleQuota(t, db); quota.ReconciledAt != nil || quota.UsedBytes != total || store.pages != 2 {
				t.Fatalf("failed inventory finalized or changed quota: %+v, pages=%d", quota, store.pages)
			}
		})
	}
}
