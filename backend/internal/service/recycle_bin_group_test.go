package service

import (
	"context"
	"fmt"
	"testing"
	"time"

	"github.com/google/uuid"
	"gorm.io/gorm"

	"light-oss/backend/internal/model"
	"light-oss/backend/internal/repository"
)

func TestRecycleBinDeleteGroupsSeparateOverlappingPrefixesWithSameDeletedAt(t *testing.T) {
	deletedAt := time.Date(2026, time.August, 23, 12, 0, 0, 123000, time.UTC)
	outerGroupID := uuid.NewString()
	innerGroupID := uuid.NewString()
	items := []model.RecycleBinObject{
		newRecycleBinGroupTestItem(4, innerGroupID, "docs/nested/.light-oss-folder", "", 0, deletedAt),
		newRecycleBinGroupTestItem(3, innerGroupID, "docs/nested/b.txt", "objects/b", 2, deletedAt),
		newRecycleBinGroupTestItem(2, outerGroupID, "docs/.light-oss-folder", "", 0, deletedAt),
		newRecycleBinGroupTestItem(1, outerGroupID, "docs/a.txt", "objects/a", 1, deletedAt),
	}

	logicalItems := recycleBinLogicalItemsFromRawItems(items)
	if len(logicalItems) != 2 {
		t.Fatalf("logical items = %d, want 2: %+v", len(logicalItems), logicalItems)
	}
	if logicalItems[0].Item.Path != "docs/nested/" || logicalItems[0].Item.Size != 2 {
		t.Fatalf("unexpected inner directory item: %+v", logicalItems[0].Item)
	}
	if logicalItems[1].Item.Path != "docs/" || logicalItems[1].Item.Size != 1 {
		t.Fatalf("unexpected outer directory item: %+v", logicalItems[1].Item)
	}

	db, _ := newStorageLifecycleTestDB(t, 1024)
	if err := db.Create(&model.Bucket{Name: "recycle-groups", CreatedAt: deletedAt, UpdatedAt: deletedAt}).Error; err != nil {
		t.Fatalf("create bucket: %v", err)
	}
	for index := range items {
		items[index].BucketName = "recycle-groups"
	}
	if err := db.Create(&items).Error; err != nil {
		t.Fatalf("create recycle bin groups: %v", err)
	}

	recycleRepo := repository.NewRecycleBinRepository(db)
	actionItems, err := loadRecycleBinActionItems(context.Background(), recycleRepo, items[2])
	if err != nil {
		t.Fatalf("load outer directory action items: %v", err)
	}
	if len(actionItems) != 2 {
		t.Fatalf("outer action group size = %d, want 2: %+v", len(actionItems), actionItems)
	}
	for _, actionItem := range actionItems {
		if actionItem.DeleteGroupID != outerGroupID {
			t.Fatalf("outer directory action crossed into delete group %q", actionItem.DeleteGroupID)
		}
	}
}

func newRecycleBinGroupTestItem(
	id uint64,
	deleteGroupID string,
	objectKey string,
	storagePath string,
	size int64,
	deletedAt time.Time,
) model.RecycleBinObject {
	return model.RecycleBinObject{
		ID:               id,
		DeleteGroupID:    deleteGroupID,
		BucketName:       "placeholder",
		ObjectKey:        objectKey,
		OriginalFilename: objectKey,
		StoragePath:      storagePath,
		Size:             size,
		ContentType:      "application/octet-stream",
		ETag:             "etag",
		Visibility:       model.VisibilityPrivate,
		CreatedAt:        deletedAt,
		DeletedAt:        deletedAt,
	}
}

func TestLargeDirectoryRecycleBinMutationsUseBoundedStatements(t *testing.T) {
	ctx := context.Background()
	bucketRepo, objects, _ := newTestSiteServices(t)
	const bucketName = "large-directory"
	if err := bucketRepo.Create(ctx, &model.Bucket{Name: bucketName}); err != nil {
		t.Fatal(err)
	}

	const count = metadataWriteBatchSize*2 + 1
	db := objects.gormDB
	recycle := NewRecycleBinService(db, bucketRepo, objects.objectRepo, objects.recycleRepo, objects.blobs)
	createdAt := time.Date(2025, 1, 2, 3, 4, 5, 0, time.UTC)
	blob := model.StorageBlob{ID: uuid.NewString(), StoragePath: "objects/shared.bin", Status: model.StorageBlobStatusActive, RefCount: count}
	if err := db.Create(&blob).Error; err != nil {
		t.Fatal(err)
	}

	rows := make([]model.Object, count)
	for i := range rows {
		rows[i] = model.Object{BucketName: bucketName, ObjectKey: fmt.Sprintf("dir/%04d", i), StoragePath: blob.StoragePath, CreatedAt: createdAt, Visibility: model.VisibilityPrivate}
	}
	if err := db.CreateInBatches(&rows, metadataWriteBatchSize).Error; err != nil {
		t.Fatal(err)
	}

	checkKeys := func(tx *gorm.DB) {
		if len(tx.Statement.Vars) > metadataWriteBatchSize+1 {
			t.Errorf("%s query/delete used %d parameters", tx.Statement.Table, len(tx.Statement.Vars))
		}
	}
	if err := db.Callback().Query().After("gorm:query").Register("test:bounded-key-lookup", checkKeys); err != nil {
		t.Fatal(err)
	}
	if err := db.Callback().Delete().After("gorm:delete").Register("test:bounded-key-delete", checkKeys); err != nil {
		t.Fatal(err)
	}
	if err := db.Callback().Create().After("gorm:create").Register("test:bounded-insert", func(tx *gorm.DB) {
		if tx.RowsAffected > metadataWriteBatchSize {
			t.Errorf("%s insert wrote %d rows", tx.Statement.Table, tx.RowsAffected)
		}
	}); err != nil {
		t.Fatal(err)
	}

	deleteDirectory := func() uint64 {
		t.Helper()
		if err := objects.DeleteFolder(ctx, bucketName, "dir/", true); err != nil {
			t.Fatal(err)
		}
		var last model.RecycleBinObject
		if err := db.Order("id DESC").First(&last).Error; err != nil {
			t.Fatal(err)
		}
		if last.ObjectKey != "dir/"+folderMarkerFilename || last.StoragePath != "" {
			t.Fatalf("last row should represent the implicit directory, got %q", last.ObjectKey)
		}
		return last.ID
	}

	id := deleteDirectory()
	// Restore visits entries by descending ID, so the first deleted file is in the last batch.
	if err := db.Exec(`CREATE TRIGGER fail_last_restore BEFORE INSERT ON objects
		WHEN NEW.object_key = 'dir/0000' BEGIN SELECT RAISE(ABORT, 'injected restore failure'); END`).Error; err != nil {
		t.Fatal(err)
	}
	failed, err := recycle.RestoreObjects(ctx, []uint64{id})
	if err != nil || failed.FailedCount != 1 {
		t.Fatalf("restore with injected failure = %+v, %v", failed, err)
	}
	if got := countStorageLifecycleRows(t, db, &model.Object{}); got != 0 {
		t.Fatalf("failed restore left %d active objects", got)
	}
	if got := countStorageLifecycleRows(t, db, &model.RecycleBinObject{}); got != count+1 {
		t.Fatalf("failed restore left %d recycle bin rows, want %d", got, count+1)
	}
	if err := db.Exec("DROP TRIGGER fail_last_restore").Error; err != nil {
		t.Fatal(err)
	}

	restore, err := recycle.RestoreObjects(ctx, []uint64{id})
	if err != nil || restore.RestoredCount != 1 {
		t.Fatalf("restore directory = %+v, %v", restore, err)
	}
	var restored int64
	if err := db.Model(&model.Object{}).Where("created_at = ?", createdAt).Count(&restored).Error; err != nil || restored != count {
		t.Fatalf("restored rows retaining creation time = %d, %v", restored, err)
	}

	id = deleteDirectory()
	purge, err := recycle.DeleteObjects(ctx, []uint64{id})
	if err != nil || purge.DeletedCount != 1 {
		t.Fatalf("purge directory = %+v, %v", purge, err)
	}
	if got := countStorageLifecycleRows(t, db, &model.RecycleBinObject{}); got != 0 {
		t.Fatalf("recycle bin contains %d rows after purge", got)
	}
	if got := countStorageLifecycleRows(t, db, &model.StorageCleanupJob{}); got != 1 {
		t.Fatalf("cleanup jobs for shared blob = %d, want 1", got)
	}
}

func TestExplorerBatchDeletePreservesExactPath(t *testing.T) {
	ctx := context.Background()
	bucketRepo, objects, _ := newTestSiteServices(t)
	const bucketName = "exact-path"
	if err := bucketRepo.Create(ctx, &model.Bucket{Name: bucketName}); err != nil {
		t.Fatal(err)
	}
	for _, key := range []string{"report", " report ", "dir/file", " dir/file"} {
		if _, err := objects.objectRepo.Create(ctx, &model.Object{BucketName: bucketName, ObjectKey: key}); err != nil {
			t.Fatal(err)
		}
	}
	result, err := objects.DeleteExplorerEntriesBatch(ctx, bucketName, []DeleteExplorerEntriesBatchItemInput{
		{Type: ExplorerBatchDeleteTypeFile, Path: " report "},
		{Type: ExplorerBatchDeleteTypeDirectory, Path: " dir/"},
	})
	if err != nil || result.DeletedCount != 2 {
		t.Fatalf("delete exact paths = %+v, %v", result, err)
	}
	remaining, err := objects.objectRepo.ListActiveKeys(ctx, bucketName)
	if err != nil || len(remaining) != 2 || remaining[0] != "dir/file" || remaining[1] != "report" {
		t.Fatalf("remaining keys = %q, %v", remaining, err)
	}
}
