package repository

import (
	"context"
	"fmt"

	"gorm.io/gorm"
	"gorm.io/gorm/clause"

	"light-oss/backend/internal/model"
)

// PublishMetadata provides operations bound to the same transaction as blob activation.
// The callback must finish using these repositories before it returns.
type PublishMetadata struct {
	Objects    PublishObjects
	Buckets    PublishBuckets
	RecycleBin PublishRecycleBin
	Sites      PublishSites
}

type PublishObjects interface {
	FindActiveForUpdate(context.Context, string, string) (*model.Object, error)
	FindActiveByKeys(context.Context, string, []string) ([]model.Object, error)
	FindActiveByKeysForUpdate(context.Context, string, []string) ([]model.Object, error)
	Create(context.Context, *model.Object) (*model.Object, error)
	Upsert(context.Context, *model.Object) (*model.Object, error)
	CreateBatch(context.Context, []model.Object, int) error
	UpsertBatch(context.Context, []model.Object, int) error
	UpdateVisibility(context.Context, string, string, model.Visibility) (*model.Object, error)
	ListAllByBucket(context.Context, string) ([]model.Object, error)
	HardDeleteByBucket(context.Context, string) error
}

type PublishBuckets interface {
	LockByName(context.Context, string) (*model.Bucket, error)
	DeleteByName(context.Context, string) (bool, error)
}

type PublishRecycleBin interface {
	Find(context.Context, uint64) (*model.RecycleBinObject, error)
	ListByDeleteGroupID(context.Context, string) ([]model.RecycleBinObject, error)
	HardDeleteByIDs(context.Context, []uint64) (int64, error)
	ListAllByBucket(context.Context, string) ([]model.RecycleBinObject, error)
	HardDeleteByBucket(context.Context, string) error
}

type PublishSites interface {
	Create(context.Context, *model.Site, []string) (*model.Site, error)
	DeleteByBucket(context.Context, string) error
}

type PublishOutcome uint8

const (
	PublishUnknown PublishOutcome = iota
	PublishRolledBack
	PublishCommitted
)

// PublishBlobs commits activation, metadata changes, and release of old references together.
// The returned boolean indicates that the cleanup worker should run after commit.
func (r *StorageBlobRepository) PublishBlobs(
	ctx context.Context,
	activations []StorageBlobActivation,
	publishMetadata func(PublishMetadata) ([]string, error),
	batchSize int,
) (bool, error) {
	cleanupQueued := false
	err := r.db.WithContext(ctx).Transaction(func(tx *gorm.DB) error {
		blobRepo := r.WithDB(tx)
		if err := blobRepo.ActivateStagingBatch(ctx, activations, batchSize); err != nil {
			return err
		}
		if publishMetadata == nil {
			return nil
		}
		released, err := publishMetadata(PublishMetadata{
			Objects:    NewObjectRepository(tx),
			Buckets:    NewBucketRepository(tx),
			RecycleBin: NewRecycleBinRepository(tx),
			Sites:      NewSiteRepository(tx),
		})
		if err != nil || len(released) == 0 {
			return err
		}
		now, err := blobRepo.DatabaseTime(ctx)
		if err != nil {
			return err
		}
		if err := blobRepo.ReleaseReferences(ctx, released, now, batchSize); err != nil {
			return err
		}
		cleanupQueued = true
		return nil
	})
	return cleanupQueued && err == nil, err
}

// ConfirmBlobPublish takes a fresh locking read after a transaction error. If the
// write rolled back, it seals and queues its staging rows before releasing the locks.
func (r *StorageBlobRepository) ConfirmBlobPublish(
	ctx context.Context,
	stagedBlobs []StorageBlobActivation,
	batchSize int,
) (PublishOutcome, error) {
	if len(stagedBlobs) == 0 {
		return PublishUnknown, fmt.Errorf("no staged blobs to confirm")
	}
	batchSize = normalizeStorageBlobBatchSize(batchSize)
	expectedByID := make(map[string]StorageBlobActivation, len(stagedBlobs))
	ids := make([]string, 0, len(stagedBlobs))
	for _, staged := range stagedBlobs {
		if staged.ID == "" {
			return PublishUnknown, fmt.Errorf("staged blob identity is missing")
		}
		if _, exists := expectedByID[staged.ID]; exists {
			return PublishUnknown, fmt.Errorf("staged blob %s is duplicated", staged.ID)
		}
		expectedByID[staged.ID] = staged
		ids = append(ids, staged.ID)
	}

	var outcome PublishOutcome
	err := r.db.WithContext(ctx).Transaction(func(tx *gorm.DB) error {
		blobsByID := make(map[string]model.StorageBlob, len(ids))
		for start := 0; start < len(ids); start += batchSize {
			end := min(start+batchSize, len(ids))
			var blobs []model.StorageBlob
			if err := tx.WithContext(ctx).
				Clauses(clause.Locking{Strength: "UPDATE"}).
				Where("id IN ?", ids[start:end]).
				Find(&blobs).Error; err != nil {
				return err
			}
			for _, blob := range blobs {
				blobsByID[blob.ID] = blob
			}
		}
		if len(blobsByID) != len(ids) {
			return fmt.Errorf("storage publish confirmation is missing blob rows")
		}

		allCommitted := true
		allRolledBack := true
		for _, id := range ids {
			blob := blobsByID[id]
			expected := expectedByID[id]
			committed := blob.Status == model.StorageBlobStatusActive &&
				blob.StoragePath == expected.StoragePath &&
				blob.Size == expected.ActualSize &&
				blob.RefCount == 1 &&
				blob.StagingPath == nil
			rolledBack := blob.Status == model.StorageBlobStatusStaging &&
				blob.StoragePath == expected.StoragePath &&
				blob.StagingPath != nil &&
				*blob.StagingPath == expected.StagingPath &&
				blob.RefCount == 0
			allCommitted = allCommitted && committed
			allRolledBack = allRolledBack && rolledBack
		}

		switch {
		case allCommitted:
			outcome = PublishCommitted
			return nil
		case allRolledBack:
			txRepo := r.WithDB(tx)
			now, err := txRepo.DatabaseTime(ctx)
			if err != nil {
				return err
			}
			if err := txRepo.SealStagingForCleanupBatch(ctx, ids, now, batchSize); err != nil {
				return err
			}
			jobs := make([]model.StorageCleanupJob, 0, len(stagedBlobs))
			for _, staged := range stagedBlobs {
				jobs = append(jobs, model.StorageCleanupJob{
					BlobID:      staged.ID,
					StoragePath: staged.StoragePath,
					NextRetryAt: now,
					LastError:   "storage publish transaction rolled back",
				})
			}
			if err := txRepo.EnqueueCleanupBatch(ctx, jobs, batchSize); err != nil {
				return err
			}
			outcome = PublishRolledBack
			return nil
		default:
			return fmt.Errorf("storage publish confirmation found mixed blob states")
		}
	})
	if err != nil {
		return PublishUnknown, err
	}
	return outcome, nil
}
