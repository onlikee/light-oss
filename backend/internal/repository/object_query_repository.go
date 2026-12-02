package repository

import (
	"context"
	"errors"

	"gorm.io/gorm/clause"

	"light-oss/backend/internal/model"
)

func (r *ObjectRepository) FindActive(ctx context.Context, bucketName string, objectKey string) (*model.Object, error) {
	var object model.Object
	err := r.db.WithContext(ctx).
		Where("bucket_name = ? AND object_key = ?", bucketName, objectKey).
		First(&object).Error
	if err != nil {
		return nil, err
	}

	return &object, nil
}

// FindActiveForRead holds the selected version against concurrent writes until
// the caller's transaction ends. Use it when opening an immutable blob handle.
func (r *ObjectRepository) FindActiveForRead(ctx context.Context, bucketName, objectKey string) (*model.Object, error) {
	db := r.db.WithContext(ctx)
	if db.Dialector.Name() == "sqlite" {
		// SQLite ignores FOR SHARE. Reserve the writer slot before reading the
		// snapshot, including in WAL mode. No rows or triggers are touched.
		if err := db.Exec("UPDATE objects SET id = id WHERE 0").Error; err != nil {
			return nil, err
		}
	}
	return r.WithDB(db.Clauses(clause.Locking{Strength: "SHARE"})).FindActive(ctx, bucketName, objectKey)
}

func (r *ObjectRepository) FindActiveForUpdate(ctx context.Context, bucketName string, objectKey string) (*model.Object, error) {
	var object model.Object
	err := r.db.WithContext(ctx).
		Clauses(clause.Locking{Strength: "UPDATE"}).
		Where("bucket_name = ? AND object_key = ?", bucketName, objectKey).
		First(&object).Error
	if err != nil {
		return nil, err
	}
	return &object, nil
}

func (r *ObjectRepository) ExistsActive(ctx context.Context, bucketName string, objectKey string) (bool, error) {
	var count int64

	err := r.db.WithContext(ctx).
		Model(&model.Object{}).
		Where("bucket_name = ? AND object_key = ?", bucketName, objectKey).
		Count(&count).Error
	if err != nil {
		return false, err
	}

	return count > 0, nil
}

func (r *ObjectRepository) ListExistingActiveKeys(ctx context.Context, bucketName string, objectKeys []string) ([]string, error) {
	if len(objectKeys) == 0 {
		return []string{}, nil
	}

	var keys []string
	err := r.db.WithContext(ctx).
		Model(&model.Object{}).
		Where("bucket_name = ?", bucketName).
		Where("object_key IN ?", objectKeys).
		Pluck("object_key", &keys).Error
	if err != nil {
		return nil, err
	}

	return keys, nil
}

func (r *ObjectRepository) FindAnyActiveByFingerprint(ctx context.Context, fileFingerprint string) (*model.Object, error) {
	var object model.Object
	err := r.db.WithContext(ctx).
		Where("file_fingerprint = ?", fileFingerprint).
		Order("created_at DESC").
		First(&object).Error
	if err != nil {
		return nil, err
	}

	return &object, nil
}

func (r *ObjectRepository) ListActive(ctx context.Context, params ListObjectsParams) ([]model.Object, error) {
	var objects []model.Object

	query := r.db.WithContext(ctx).Model(&model.Object{}).
		Where("bucket_name = ?", params.BucketName)

	query = applyObjectKeyPrefixFilter(query, params.Prefix)
	if params.Cursor != nil {
		query = query.Where(
			"(created_at < ?) OR (created_at = ? AND id < ?)",
			params.Cursor.CreatedAt,
			params.Cursor.CreatedAt,
			params.Cursor.ID,
		)
	}

	err := query.
		Order("created_at DESC").
		Order("id DESC").
		Limit(params.Limit).
		Find(&objects).Error
	return objects, err
}

// ListArchiveEntries selects one consistent manifest and bounds the metadata
// retained by a download, including directory markers.
func (r *ObjectRepository) ListArchiveEntries(ctx context.Context, bucketName, prefix string, limit int) ([]model.Object, error) {
	if limit <= 0 {
		return nil, errors.New("archive manifest limit must be positive")
	}
	var objects []model.Object
	query := r.db.WithContext(ctx).Model(&model.Object{}).Where("bucket_name = ?", bucketName)
	err := applyObjectKeyPrefixFilter(query, prefix).
		Select("bucket_name", "object_key", "storage_path", "size", "updated_at").
		Order("object_key ASC").Limit(limit).Find(&objects).Error
	return objects, err
}

func (r *ObjectRepository) ListActiveKeys(ctx context.Context, bucketName string) ([]string, error) {
	var keys []string

	err := r.db.WithContext(ctx).
		Model(&model.Object{}).
		Where("bucket_name = ?", bucketName).
		Order("object_key ASC").
		Pluck("object_key", &keys).Error
	return keys, err
}

func (r *ObjectRepository) FindActiveByKeys(ctx context.Context, bucketName string, objectKeys []string) ([]model.Object, error) {
	if len(objectKeys) == 0 {
		return []model.Object{}, nil
	}

	var objects []model.Object
	err := r.db.WithContext(ctx).
		Where("bucket_name = ?", bucketName).
		Where("object_key IN ?", objectKeys).
		Find(&objects).Error
	if err != nil {
		return nil, err
	}

	return objects, nil
}

func (r *ObjectRepository) FindActiveByKeysForUpdate(ctx context.Context, bucketName string, objectKeys []string) ([]model.Object, error) {
	if len(objectKeys) == 0 {
		return []model.Object{}, nil
	}

	var objects []model.Object
	err := r.db.WithContext(ctx).
		Clauses(clause.Locking{Strength: "UPDATE"}).
		Where("bucket_name = ?", bucketName).
		Where("object_key IN ?", objectKeys).
		Find(&objects).Error
	return objects, err
}

func (r *ObjectRepository) ListActiveByPrefixForUpdateOrdered(ctx context.Context, bucketName string, prefix string) ([]model.Object, error) {
	var objects []model.Object

	query := r.db.WithContext(ctx).
		Clauses(clause.Locking{Strength: "UPDATE"}).
		Where("bucket_name = ?", bucketName)

	query = applyObjectKeyPrefixFilter(query, prefix)

	err := query.
		Order("object_key ASC").
		Find(&objects).Error
	return objects, err
}

func (r *ObjectRepository) ListAllByBucket(ctx context.Context, bucketName string) ([]model.Object, error) {
	var objects []model.Object

	err := r.db.WithContext(ctx).
		Where("bucket_name = ?", bucketName).
		Order("id ASC").
		Find(&objects).Error
	return objects, err
}

func (r *ObjectRepository) ExistsActiveWithPrefix(ctx context.Context, bucketName string, prefix string) (bool, error) {
	var count int64

	query := r.db.WithContext(ctx).
		Model(&model.Object{}).
		Where("bucket_name = ?", bucketName)

	query = applyObjectKeyPrefixFilter(query, prefix)

	if err := query.Count(&count).Error; err != nil {
		return false, err
	}

	return count > 0, nil
}

func (r *ObjectRepository) ExistsActiveWithPrefixExceptKey(ctx context.Context, bucketName string, prefix string, excludedKey string) (bool, error) {
	var count int64

	query := r.db.WithContext(ctx).
		Model(&model.Object{}).
		Where("bucket_name = ?", bucketName)
	query = applyObjectKeyPrefixFilter(query, prefix)

	if excludedKey != "" {
		query = query.Where("object_key <> ?", excludedKey)
	}

	if err := query.Count(&count).Error; err != nil {
		return false, err
	}

	return count > 0, nil
}

func (r *ObjectRepository) ExistsActiveByStoragePath(ctx context.Context, storagePath string) (bool, error) {
	var count int64

	err := r.db.WithContext(ctx).
		Model(&model.Object{}).
		Where("storage_path = ?", storagePath).
		Count(&count).Error
	if err != nil {
		return false, err
	}

	return count > 0, nil
}
