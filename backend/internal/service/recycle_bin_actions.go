package service

import (
	"context"
	"errors"
	"net/http"
	"time"

	"gorm.io/gorm"

	"light-oss/backend/internal/model"
	apperrors "light-oss/backend/internal/pkg/errors"
	"light-oss/backend/internal/repository"
)

func (s *RecycleBinService) restoreObject(ctx context.Context, itemID uint64) (RecycleBinFailedItem, error) {
	failedItem := RecycleBinFailedItem{ID: itemID}

	err := s.gormDB.WithContext(ctx).Transaction(func(tx *gorm.DB) error {
		recycleRepo := s.recycleRepo.WithDB(tx)
		objectRepo := s.objectRepo.WithDB(tx)
		bucketRepo := s.bucketRepo.WithDB(tx)

		item, err := recycleRepo.Find(ctx, itemID)
		if err != nil {
			if errors.Is(err, repository.ErrNotFound) {
				return apperrors.New(http.StatusNotFound, "recycle_bin_item_not_found", "recycle bin item not found")
			}

			return apperrors.Wrap(http.StatusInternalServerError, "recycle_bin_restore_failed", "failed to load recycle bin item", err)
		}

		failedItem.BucketName = item.BucketName
		failedItem.Path = recycleBinObjectPath(*item)

		groupItems, err := loadRecycleBinActionItems(ctx, recycleRepo, *item)
		if err != nil {
			return apperrors.Wrap(http.StatusInternalServerError, "recycle_bin_restore_failed", "failed to load recycle bin item group", err)
		}

		exists, err := bucketRepo.Exists(ctx, item.BucketName)
		if err != nil {
			return apperrors.Wrap(http.StatusInternalServerError, "bucket_lookup_failed", "failed to look up bucket", err)
		}
		if !exists {
			return apperrors.New(http.StatusNotFound, "bucket_not_found", "bucket not found")
		}

		restoreKeys := make([]string, 0, len(groupItems))
		restoredObjects := make([]model.Object, 0, len(groupItems))
		updatedAt := time.Now().UTC()
		for _, restoreTarget := range groupItems {
			if shouldSkipRecycleBinRestoreItem(restoreTarget) {
				continue
			}
			restoreKeys = append(restoreKeys, restoreTarget.ObjectKey)
			restoredObjects = append(restoredObjects, model.Object{
				BucketName:       restoreTarget.BucketName,
				ObjectKey:        restoreTarget.ObjectKey,
				OriginalFilename: restoreTarget.OriginalFilename,
				StoragePath:      restoreTarget.StoragePath,
				Size:             restoreTarget.Size,
				ContentType:      restoreTarget.ContentType,
				ETag:             restoreTarget.ETag,
				FileFingerprint:  restoreTarget.FileFingerprint,
				Visibility:       restoreTarget.Visibility,
				CreatedAt:        restoreTarget.CreatedAt,
				UpdatedAt:        updatedAt,
			})
		}

		for start := 0; start < len(restoreKeys); start += metadataWriteBatchSize {
			end := min(start+metadataWriteBatchSize, len(restoreKeys))
			existingKeys, err := objectRepo.ListExistingActiveKeys(ctx, item.BucketName, restoreKeys[start:end])
			if err != nil {
				return apperrors.Wrap(http.StatusInternalServerError, "object_lookup_failed", "failed to look up object", err)
			}
			if len(existingKeys) > 0 {
				return apperrors.New(http.StatusConflict, "object_exists", "object already exists")
			}
		}

		if len(restoredObjects) > 0 {
			if err := objectRepo.InsertBatch(ctx, restoredObjects, metadataWriteBatchSize); err != nil {
				if errors.Is(err, repository.ErrDuplicate) {
					return apperrors.New(http.StatusConflict, "object_exists", "object already exists")
				}
				if errors.Is(err, repository.ErrForeignKey) {
					return apperrors.New(http.StatusNotFound, "bucket_not_found", "bucket not found")
				}

				return apperrors.Wrap(http.StatusInternalServerError, "recycle_bin_restore_failed", "failed to restore object", err)
			}
		}

		deleted, err := deleteObjectIDsInBatches(ctx, recycleBinObjectIDs(groupItems), recycleRepo.HardDeleteByIDs)
		if err != nil {
			return apperrors.Wrap(http.StatusInternalServerError, "recycle_bin_restore_failed", "failed to remove recycle bin item", err)
		}
		if deleted != int64(len(groupItems)) {
			return apperrors.New(http.StatusNotFound, "recycle_bin_item_not_found", "recycle bin item not found")
		}

		return nil
	})
	return failedItem, err
}

func (s *RecycleBinService) deleteObject(ctx context.Context, itemID uint64) (RecycleBinFailedItem, error) {
	failedItem := RecycleBinFailedItem{ID: itemID}

	err := s.blobs.Publish(ctx, nil, func(tx repository.PublishMetadata) ([]string, error) {
		recycleRepo := tx.RecycleBin

		item, err := recycleRepo.Find(ctx, itemID)
		if err != nil {
			if errors.Is(err, repository.ErrNotFound) {
				return nil, apperrors.New(http.StatusNotFound, "recycle_bin_item_not_found", "recycle bin item not found")
			}

			return nil, apperrors.Wrap(http.StatusInternalServerError, "recycle_bin_delete_failed", "failed to load recycle bin item", err)
		}

		failedItem.BucketName = item.BucketName
		failedItem.Path = recycleBinObjectPath(*item)
		groupItems, err := loadRecycleBinActionItems(ctx, recycleRepo, *item)
		if err != nil {
			return nil, apperrors.Wrap(http.StatusInternalServerError, "recycle_bin_delete_failed", "failed to load recycle bin item group", err)
		}
		storagePaths := recycleBinObjectStoragePaths(groupItems)

		deleted, err := deleteObjectIDsInBatches(ctx, recycleBinObjectIDs(groupItems), recycleRepo.HardDeleteByIDs)
		if err != nil {
			return nil, apperrors.Wrap(http.StatusInternalServerError, "recycle_bin_delete_failed", "failed to delete recycle bin item", err)
		}
		if deleted != int64(len(groupItems)) {
			return nil, apperrors.New(http.StatusNotFound, "recycle_bin_item_not_found", "recycle bin item not found")
		}

		return storagePaths, nil
	})

	return failedItem, err
}

// The caller owns a transaction spanning every batch and its associated metadata changes.
func deleteObjectIDsInBatches(ctx context.Context, ids []uint64, deleteBatch func(context.Context, []uint64) (int64, error)) (int64, error) {
	var deleted int64
	for start := 0; start < len(ids); start += metadataWriteBatchSize {
		end := min(start+metadataWriteBatchSize, len(ids))
		rows, err := deleteBatch(ctx, ids[start:end])
		if err != nil {
			return 0, err
		}
		deleted += rows
	}
	return deleted, nil
}

func validateRecycleBinItemIDs(itemIDs []uint64) ([]uint64, error) {
	if len(itemIDs) == 0 {
		return nil, apperrors.New(http.StatusBadRequest, "invalid_request", "item_ids must contain at least one entry")
	}
	if len(itemIDs) > maxExplorerLimit {
		return nil, apperrors.New(http.StatusBadRequest, "invalid_request", "item_ids must contain at most 200 entries")
	}

	seen := make(map[uint64]struct{}, len(itemIDs))
	normalized := make([]uint64, 0, len(itemIDs))
	for _, itemID := range itemIDs {
		if itemID == 0 {
			return nil, apperrors.New(http.StatusBadRequest, "invalid_request", "item_ids must contain positive integers")
		}
		if _, exists := seen[itemID]; exists {
			continue
		}

		seen[itemID] = struct{}{}
		normalized = append(normalized, itemID)
	}

	return normalized, nil
}
