package service

import (
	"context"
	"errors"
	"fmt"
	"time"

	"github.com/google/uuid"
	"go.uber.org/zap"

	"light-oss/backend/internal/model"
	"light-oss/backend/internal/repository"
	"light-oss/backend/internal/storage"
)

type StorageReconciliationStore interface {
	Identity(context.Context) (string, error)
	// Inspect reports a payload's byte size and existence. Backend errors (including
	// unexpected filesystem entry types) must be distinguished from absence.
	Inspect(ctx context.Context, key string) (size int64, exists bool, err error)
	// VisitManaged synchronously visits all managed payloads in bounded pages,
	// stopping on cancellation or the first visitor or backend error.
	VisitManaged(ctx context.Context, pageSize int, visit func([]storage.ManagedObject) error) error
}

type StorageReconciliationReport struct {
	TrackedBlobs      int
	RegisteredOrphans int
	MissingActive     int
}

type StorageReconciler struct {
	logger     *zap.Logger
	store      StorageReconciliationStore
	blobRepo   *repository.StorageBlobRepository
	stagingTTL time.Duration
}

const (
	storageReconciliationLockWait = 30 * time.Second
	inventoryPageSize             = 256
)

func NewStorageReconciler(
	logger *zap.Logger,
	store StorageReconciliationStore,
	blobRepo *repository.StorageBlobRepository,
	stagingTTL time.Duration,
) *StorageReconciler {
	if stagingTTL <= 0 {
		stagingTTL = defaultStagingTTL
	}
	return &StorageReconciler{
		logger:     logger,
		store:      store,
		blobRepo:   blobRepo,
		stagingTTL: stagingTTL,
	}
}

func (r *StorageReconciler) Reconcile(ctx context.Context) (*StorageReconciliationReport, error) {
	var report *StorageReconciliationReport
	err := r.blobRepo.WithReconciliationLock(ctx, storageReconciliationLockWait, func(lockedRepo *repository.StorageBlobRepository) error {
		storageID, err := r.store.Identity(ctx)
		if err != nil {
			return fmt.Errorf("read storage identity: %w", err)
		}
		newlyBound, err := lockedRepo.ClaimStorageIdentity(ctx, storageID)
		if err != nil {
			return err
		}

		report, err = r.reconcileLocked(ctx, lockedRepo)
		if err != nil && newlyBound && (report == nil || report.RegisteredOrphans == 0) {
			releaseCtx, cancel := context.WithTimeout(context.WithoutCancel(ctx), 5*time.Second)
			defer cancel()
			if releaseErr := lockedRepo.ReleaseStorageIdentity(releaseCtx, storageID); releaseErr != nil {
				return errors.Join(err, fmt.Errorf("release failed storage identity binding: %w", releaseErr))
			}
		}
		return err
	})
	return report, err
}

func (r *StorageReconciler) reconcileLocked(
	ctx context.Context,
	blobRepo *repository.StorageBlobRepository,
) (*StorageReconciliationReport, error) {
	if err := blobRepo.MarkReconciliationStarted(ctx); err != nil {
		return nil, fmt.Errorf("mark storage reconciliation started: %w", err)
	}
	now, err := blobRepo.DatabaseTime(ctx)
	if err != nil {
		return nil, fmt.Errorf("read database time: %w", err)
	}
	if err := r.sealExpiredStaging(ctx, blobRepo, now); err != nil {
		return nil, fmt.Errorf("seal expired staging blobs: %w", err)
	}

	// Complete the active-content check before changing any orphan accounting:
	// a missing active blob may mean this instance has mounted the wrong store.
	report := &StorageReconciliationReport{}
	var firstMissing string
	err = blobRepo.VisitInventoryLedger(ctx, inventoryPageSize, func(blobs []model.StorageBlob) error {
		report.TrackedBlobs += len(blobs)
		for _, blob := range blobs {
			if blob.Status != model.StorageBlobStatusActive {
				continue
			}
			size, exists, err := r.store.Inspect(ctx, blob.StoragePath)
			if err != nil {
				return fmt.Errorf("inspect active blob %s: %w", blob.StoragePath, err)
			}
			if !exists {
				if report.MissingActive == 0 {
					firstMissing = blob.StoragePath
				}
				report.MissingActive++
				continue
			}
			if size < 0 || uint64(size) != blob.Size {
				return fmt.Errorf("active blob %s physical size %d does not match ledger size %d", blob.StoragePath, size, blob.Size)
			}
		}
		return ctx.Err()
	})
	if err != nil {
		return report, fmt.Errorf("check storage blob ledger: %w", err)
	}
	if report.MissingActive > 0 {
		return report, fmt.Errorf("storage reconciliation found %d active blobs without physical content; first missing path: %s", report.MissingActive, firstMissing)
	}

	err = r.store.VisitManaged(ctx, inventoryPageSize, func(page []storage.ManagedObject) error {
		if len(page) == 0 {
			return ctx.Err()
		}
		if len(page) > inventoryPageSize {
			return fmt.Errorf("storage inventory exceeded page size %d", inventoryPageSize)
		}
		keys := make([]string, len(page))
		for i, object := range page {
			keys[i] = object.Key
		}
		tracked, err := blobRepo.TrackedInventoryPaths(ctx, keys)
		if err != nil {
			return err
		}
		for _, object := range page {
			if err := ctx.Err(); err != nil {
				return err
			}
			if tracked[object.Key] {
				continue
			}
			if err := r.registerUntrackedObject(ctx, blobRepo, report, object); err != nil {
				return err
			}
			tracked[object.Key] = true
		}
		return nil
	})
	if err != nil {
		return report, fmt.Errorf("visit managed storage: %w", err)
	}
	if err := blobRepo.ValidateAndMarkReconciled(ctx, now); err != nil {
		return report, fmt.Errorf("validate storage ledger and mark reconciliation complete: %w", err)
	}
	r.logger.Info(
		"storage reconciliation completed",
		zap.Int("tracked_blobs", report.TrackedBlobs),
		zap.Int("registered_orphans", report.RegisteredOrphans),
	)
	return report, nil
}

func (r *StorageReconciler) registerUntrackedObject(
	ctx context.Context,
	repo *repository.StorageBlobRepository,
	report *StorageReconciliationReport,
	object storage.ManagedObject,
) error {
	if object.Key == "" || object.Size < 0 {
		return fmt.Errorf("managed object %q has an empty key or negative size", object.Key)
	}
	// Listing and the ledger lookup can straddle a concurrent publish or
	// cleanup. Recheck candidates before charging them as physical orphans.
	tracked, err := repo.ManagedPathExists(ctx, object.Key)
	if err != nil || tracked {
		return err
	}
	size, exists, err := r.store.Inspect(ctx, object.Key)
	if err != nil || !exists {
		return err
	}
	if size != object.Size {
		return fmt.Errorf("managed object %s changed size during reconciliation", object.Key)
	}
	orphan := &model.StorageBlob{
		ID: uuid.NewString(), StoragePath: object.Key, Size: uint64(size),
		Status: model.StorageBlobStatusOrphaned,
	}
	if err := repo.RegisterOrphan(ctx, orphan); err != nil {
		existing, findErr := repo.FindByStoragePath(ctx, object.Key)
		if findErr != nil {
			return fmt.Errorf("register orphan %s: %w", object.Key, err)
		}
		// A database may use case-insensitive uniqueness for managed paths.
		// A collating alias is a distinct physical payload, never proof that
		// this key was registered successfully.
		if existing.StoragePath != object.Key {
			return fmt.Errorf("managed key %q conflicts with ledger path %q: %w", object.Key, existing.StoragePath, err)
		}
		if existing.ID != orphan.ID {
			return nil
		}
	}
	report.RegisteredOrphans++
	r.logger.Warn("unreferenced managed object registered as orphan",
		zap.String("blob_id", orphan.ID), zap.String("storage_path", object.Key), zap.Uint64("size_bytes", orphan.Size))
	return nil
}

func (r *StorageReconciler) sealExpiredStaging(
	ctx context.Context,
	blobRepo *repository.StorageBlobRepository,
	now time.Time,
) error {
	for {
		sealed, err := blobRepo.ExpireStagingForCleanup(
			ctx,
			now.Add(-r.stagingTTL),
			defaultCleanupBatchSize,
			now,
		)
		if err != nil {
			return err
		}
		if sealed < defaultCleanupBatchSize {
			return nil
		}
	}
}
