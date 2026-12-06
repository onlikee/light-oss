package repository

import (
	"context"

	"gorm.io/gorm"

	"light-oss/backend/internal/model"
)

// VisitInventoryLedger pages over the primary key; each query is closed before
// the visitor inspects storage, including on a pinned reconciliation connection.
func (r *StorageBlobRepository) VisitInventoryLedger(ctx context.Context, pageSize int, visit func([]model.StorageBlob) error) error {
	var rows []model.StorageBlob
	return r.db.WithContext(ctx).Select("id", "storage_path", "status", "size").
		FindInBatches(&rows, pageSize, func(_ *gorm.DB, _ int) error { return visit(rows) }).Error
}

func (r *StorageBlobRepository) TrackedInventoryPaths(ctx context.Context, keys []string) (map[string]bool, error) {
	var paths []string
	err := r.db.WithContext(ctx).Raw(`
		SELECT storage_path FROM storage_blobs WHERE storage_path IN ?
		UNION ALL
		SELECT staging_path FROM storage_blobs WHERE staging_path IN ?`, keys, keys).
		Scan(&paths).Error
	if err != nil {
		return nil, err
	}
	tracked := make(map[string]bool, len(paths))
	for _, path := range paths {
		tracked[path] = true
	}
	return tracked, nil
}
