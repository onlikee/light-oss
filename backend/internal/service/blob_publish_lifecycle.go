package service

import (
	"context"
	"errors"
	"fmt"
	"time"

	"go.uber.org/zap"

	"light-oss/backend/internal/repository"
)

func (s *BlobLifecycleService) Publish(
	ctx context.Context,
	stagedBlobs []*StagedBlob,
	publishMetadata func(repository.PublishMetadata) ([]string, error),
) error {
	if leaseErr := stagedBlobsLeaseError(stagedBlobs); leaseErr != nil {
		stopStagedBlobLeases(stagedBlobs)
		s.triggerCleanup(ctx)
		return fmt.Errorf("renew staging lease: %w", leaseErr)
	}
	defer stopStagedBlobLeases(stagedBlobs)

	activations := make([]repository.StorageBlobActivation, len(stagedBlobs))
	for i, staged := range stagedBlobs {
		if staged == nil {
			return fmt.Errorf("staged blob identity is missing")
		}
		activations[i] = staged.activation()
	}
	transactionStartedAt := time.Now()
	cleanupQueued, err := s.blobRepo.PublishBlobs(ctx, activations, publishMetadata, blobLedgerWriteBatchSize)
	s.metrics.RecordTransaction(time.Since(transactionStartedAt), err)
	if err != nil {
		if len(stagedBlobs) == 0 {
			return err
		}

		confirmationCtx, cancel := context.WithTimeout(context.WithoutCancel(ctx), 5*time.Second)
		outcome, confirmationErr := s.blobRepo.ConfirmBlobPublish(confirmationCtx, activations, blobLedgerWriteBatchSize)
		cancel()
		switch outcome {
		case repository.PublishCommitted:
			s.logger.Error(
				"activated storage blobs observed after transaction error; preserving committed state",
				zap.Int("blob_count", len(stagedBlobs)),
				zap.Error(err),
			)
			s.triggerCleanup(ctx)
			return errors.Join(err, fmt.Errorf("storage publish result is uncertain; activated blobs were preserved"))
		case repository.PublishRolledBack:
			s.triggerCleanup(ctx)
			return err
		default:
			s.logger.Error(
				"storage publish outcome is uncertain; preserving tracked blobs for recovery",
				zap.Int("blob_count", len(stagedBlobs)),
				zap.Error(err),
				zap.NamedError("confirmation_error", confirmationErr),
			)
			return errors.Join(err, fmt.Errorf("confirm storage publish outcome: %w", confirmationErr))
		}
	}

	if cleanupQueued {
		s.triggerCleanup(ctx)
	}
	return nil
}

func (b *StagedBlob) activation() repository.StorageBlobActivation {
	return repository.StorageBlobActivation{
		ID:          b.ID,
		ActualSize:  b.Size,
		StoragePath: b.StoragePath,
		StagingPath: b.StagingPath,
	}
}
