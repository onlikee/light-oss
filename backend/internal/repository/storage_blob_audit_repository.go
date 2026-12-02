package repository

import (
	"context"
	"database/sql"
	"encoding/hex"
	"errors"
	"fmt"
	"time"

	"gorm.io/gorm"
	"gorm.io/gorm/clause"

	"light-oss/backend/internal/model"
)

func (r *StorageBlobRepository) ValidateAndMarkReconciled(ctx context.Context, reconciledAt time.Time) error {
	return r.db.WithContext(ctx).Transaction(func(tx *gorm.DB) error {
		var quota model.SystemStorageQuota
		if err := tx.Clauses(clause.Locking{Strength: "UPDATE"}).
			Where("id = ?", systemStorageQuotaRowID).
			First(&quota).Error; err != nil {
			return err
		}

		totals, err := auditStorageLedger(tx)
		if err != nil {
			return err
		}
		if quota.UsedBytes != totals.used || quota.ReservedBytes != totals.reserved {
			return fmt.Errorf(
				"storage quota ledger mismatch: used_bytes=%d expected=%d reserved_bytes=%d expected=%d",
				quota.UsedBytes,
				totals.used,
				quota.ReservedBytes,
				totals.reserved,
			)
		}

		result := tx.Model(&model.SystemStorageQuota{}).
			Where("id = ?", systemStorageQuotaRowID).
			Update("reconciled_at", reconciledAt)
		if result.Error != nil {
			return result.Error
		}
		return nil
	}, &sql.TxOptions{Isolation: sql.LevelRepeatableRead})
}

// Storage paths are opaque, byte-exact identifiers, including on databases
// configured with a case-insensitive text collation. HEX produces the same
// grouping key on both supported dialects.
const metadataReferenceKeys = `
	SELECT HEX(storage_path) AS path_key, size FROM objects WHERE LENGTH(storage_path) > 0
	UNION ALL
	SELECT HEX(storage_path) AS path_key, size FROM recycle_bin_objects WHERE LENGTH(storage_path) > 0`

type ledgerTotals struct {
	used, reserved uint64
}

func auditStorageLedger(tx *gorm.DB) (ledgerTotals, error) {
	var totals ledgerTotals

	// Catch unmatched references and overlapping staging/final names before
	// walking the ledger. A folder marker with an empty path owns no content.
	var pathKey string
	var owners uint64
	err := tx.Raw(`WITH names AS (
		SELECT HEX(storage_path) AS path_key, 1 AS owner, 1 AS final_owner, 0 AS ref FROM storage_blobs
		UNION ALL
		SELECT HEX(staging_path), 1, 0, 0 FROM storage_blobs WHERE LENGTH(staging_path) > 0
		UNION ALL
		SELECT path_key, 0, 0, 1 FROM (`+metadataReferenceKeys+`) AS metadata_refs
	)
	SELECT path_key, SUM(owner) FROM names
	GROUP BY path_key
	HAVING SUM(owner) > 1 OR (SUM(ref) > 0 AND SUM(final_owner) = 0)
	LIMIT 1`).Row().Scan(&pathKey, &owners)
	if err == nil {
		path, decodeErr := hex.DecodeString(pathKey)
		if decodeErr != nil {
			return totals, decodeErr
		}
		if owners > 1 {
			return totals, fmt.Errorf("managed storage path %s is claimed %d times", path, owners)
		}
		return totals, fmt.Errorf("storage reference path %s has no storage blob ledger entry", path)
	}
	if !errors.Is(err, sql.ErrNoRows) {
		return totals, err
	}

	var jobID uint64
	err = tx.Raw(`SELECT j.id FROM storage_cleanup_jobs j
		LEFT JOIN storage_blobs b ON b.id = j.blob_id
		WHERE b.id IS NULL OR HEX(j.blob_id) <> HEX(b.id)
		   OR HEX(j.storage_path) <> HEX(b.storage_path) LIMIT 1`).Row().Scan(&jobID)
	if err == nil {
		return totals, fmt.Errorf("cleanup job %d does not match its storage blob", jobID)
	}
	if !errors.Is(err, sql.ErrNoRows) {
		return totals, err
	}

	// SQL aggregates references once. Only one blob and its reference/cleanup
	// summary are live in Go at a time, within the caller's single snapshot.
	rows, err := tx.Raw(`WITH metadata_refs AS (` + metadataReferenceKeys + `),
		ref_counts AS (
			SELECT path_key, COUNT(*) AS n, MIN(size) AS lo, MAX(size) AS hi
			FROM metadata_refs GROUP BY path_key
		)
		SELECT b.id, b.storage_path, b.staging_path, b.size, b.ref_count, b.status,
		       b.staging_lease_expires_at IS NOT NULL, j.id IS NOT NULL,
		       COALESCE(r.n, 0), COALESCE(r.lo, 0), COALESCE(r.hi, 0)
		FROM storage_blobs b
		LEFT JOIN ref_counts r ON r.path_key = HEX(b.storage_path)
		LEFT JOIN storage_cleanup_jobs j ON j.blob_id = b.id`).Rows()
	if err != nil {
		return totals, err
	}
	defer rows.Close()
	for rows.Next() {
		var blob model.StorageBlob
		var hasStagingLease, hasCleanup bool
		var referenceCount uint64
		var lo, hi int64
		if err := rows.Scan(&blob.ID, &blob.StoragePath, &blob.StagingPath, &blob.Size, &blob.RefCount,
			&blob.Status, &hasStagingLease, &hasCleanup, &referenceCount, &lo, &hi); err != nil {
			return totals, err
		}
		if blob.StoragePath == "" {
			return totals, fmt.Errorf("storage blob %s has an empty storage path", blob.ID)
		}
		if referenceCount > 0 && (lo < 0 || lo != hi || uint64(lo) != blob.Size) {
			return totals, fmt.Errorf("storage blob %s ledger size %d does not match metadata size range %d..%d", blob.ID, blob.Size, lo, hi)
		}
		if err := totals.include(blob, referenceCount, hasCleanup, hasStagingLease); err != nil {
			return totals, err
		}
	}
	return totals, rows.Err()
}

func (totals *ledgerTotals) include(blob model.StorageBlob, referenceCount uint64, hasCleanup, hasStagingLease bool) error {
	hasStagingPath := blob.StagingPath != nil && *blob.StagingPath != ""
	switch blob.Status {
	case model.StorageBlobStatusActive:
		if hasCleanup {
			return fmt.Errorf("active storage blob %s has a cleanup job", blob.ID)
		}
		if hasStagingPath {
			return fmt.Errorf("active storage blob %s retains staging path %s", blob.ID, *blob.StagingPath)
		}
		if hasStagingLease {
			return fmt.Errorf("active storage blob %s retains a staging lease", blob.ID)
		}
		if referenceCount == 0 || blob.RefCount != referenceCount {
			return fmt.Errorf("active storage blob %s reference count %d does not match metadata references %d", blob.ID, blob.RefCount, referenceCount)
		}
		if err := addStorageLedgerBytes(&totals.used, blob.Size); err != nil {
			return err
		}
	case model.StorageBlobStatusStaging:
		if !hasStagingPath || !hasStagingLease || blob.RefCount != 0 || referenceCount != 0 {
			return fmt.Errorf("staging storage blob %s has inconsistent staging path or references", blob.ID)
		}
		if err := addStorageLedgerBytes(&totals.reserved, blob.Size); err != nil {
			return err
		}
	case model.StorageBlobStatusPendingDelete:
		if blob.RefCount != 0 || referenceCount != 0 {
			return fmt.Errorf("pending-delete storage blob %s still has references", blob.ID)
		}
		if hasStagingLease {
			return fmt.Errorf("pending-delete storage blob %s retains a staging lease", blob.ID)
		}
		if !hasCleanup {
			return fmt.Errorf("pending-delete storage blob %s has no cleanup job", blob.ID)
		}
		if hasStagingPath {
			if err := addStorageLedgerBytes(&totals.reserved, blob.Size); err != nil {
				return err
			}
		} else if err := addStorageLedgerBytes(&totals.used, blob.Size); err != nil {
			return err
		}
	case model.StorageBlobStatusOrphaned:
		if hasCleanup {
			return fmt.Errorf("orphaned storage blob %s has a cleanup job", blob.ID)
		}
		if hasStagingPath || hasStagingLease || blob.RefCount != 0 || referenceCount != 0 {
			return fmt.Errorf("orphaned storage blob %s has a staging path or references", blob.ID)
		}
		if err := addStorageLedgerBytes(&totals.used, blob.Size); err != nil {
			return err
		}
	default:
		return fmt.Errorf("storage blob %s has unsupported status %s", blob.ID, blob.Status)
	}
	return nil
}

func (r *StorageBlobRepository) MarkReconciliationStarted(ctx context.Context) error {
	result := r.db.WithContext(ctx).Model(&model.SystemStorageQuota{}).
		Where("id = ?", systemStorageQuotaRowID).
		UpdateColumn("reconciled_at", nil)
	if result.Error != nil || result.RowsAffected > 0 {
		return result.Error
	}

	var quota model.SystemStorageQuota
	if err := r.db.WithContext(ctx).
		Select("id").
		Where("id = ?", systemStorageQuotaRowID).
		First(&quota).Error; err != nil {
		return err
	}
	return nil
}

func (r *StorageBlobRepository) ClaimStorageIdentity(ctx context.Context, storageID string) (bool, error) {
	result := r.db.WithContext(ctx).Model(&model.SystemStorageQuota{}).
		Where("id = ? AND storage_id IS NULL", systemStorageQuotaRowID).
		UpdateColumn("storage_id", storageID)
	if result.Error != nil {
		return false, result.Error
	}
	if result.RowsAffected == 1 {
		return true, nil
	}

	var quota model.SystemStorageQuota
	if err := r.db.WithContext(ctx).
		Select("storage_id").
		Where("id = ?", systemStorageQuotaRowID).
		First(&quota).Error; err != nil {
		return false, err
	}
	if quota.StorageID == nil || *quota.StorageID != storageID {
		return false, fmt.Errorf("storage root identity does not match the database binding")
	}
	return false, nil
}

func (r *StorageBlobRepository) ReleaseStorageIdentity(ctx context.Context, storageID string) error {
	result := r.db.WithContext(ctx).Model(&model.SystemStorageQuota{}).
		Where("id = ? AND storage_id = ?", systemStorageQuotaRowID, storageID).
		UpdateColumn("storage_id", nil)
	if result.Error != nil {
		return result.Error
	}
	if result.RowsAffected != 1 {
		return fmt.Errorf("failed storage identity binding changed concurrently")
	}
	return nil
}

func (r *StorageBlobRepository) CleanupJobCount(ctx context.Context) (int64, error) {
	var count int64
	err := r.db.WithContext(ctx).Model(&model.StorageCleanupJob{}).Count(&count).Error
	return count, err
}

func (r *StorageBlobRepository) DatabaseTime(ctx context.Context) (time.Time, error) {
	if r.db.Dialector.Name() == "mysql" {
		var now time.Time
		if err := r.db.WithContext(ctx).Raw("SELECT UTC_TIMESTAMP(6)").Scan(&now).Error; err != nil {
			return time.Time{}, err
		}
		return now.UTC(), nil
	}

	var value string
	if err := r.db.WithContext(ctx).
		Raw("SELECT STRFTIME('%Y-%m-%dT%H:%M:%fZ', 'now')").
		Scan(&value).Error; err != nil {
		return time.Time{}, err
	}
	now, err := time.Parse("2006-01-02T15:04:05.000Z", value)
	if err != nil {
		return time.Time{}, fmt.Errorf("parse database time %q: %w", value, err)
	}
	return now.UTC(), nil
}
