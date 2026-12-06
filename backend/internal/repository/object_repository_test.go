package repository

import (
	"context"
	"slices"
	"strings"
	"testing"
	"unicode/utf8"

	"github.com/glebarez/sqlite"
	"gorm.io/gorm"

	"light-oss/backend/internal/model"
)

func TestListActiveByPrefixForUpdateOrderedAddsUpdateLock(t *testing.T) {
	db, err := gorm.Open(sqlite.Open("file:object-prefix-lock?mode=memory&cache=shared"), &gorm.Config{})
	if err != nil {
		t.Fatalf("open test db: %v", err)
	}
	if err := db.AutoMigrate(&model.Object{}); err != nil {
		t.Fatalf("migrate objects: %v", err)
	}
	if err := db.Create(testRepositoryObject("bucket", "docs/a.txt")).Error; err != nil {
		t.Fatalf("create object: %v", err)
	}

	sawUpdateLock := false
	if err := db.Callback().Query().Before("gorm:query").Register("test:prefix-update-lock", func(tx *gorm.DB) {
		if _, ok := tx.Statement.Clauses["FOR"]; ok {
			sawUpdateLock = true
		}
	}); err != nil {
		t.Fatalf("register query callback: %v", err)
	}

	objects, err := NewObjectRepository(db).ListActiveByPrefixForUpdateOrdered(context.Background(), "bucket", "docs/")
	if err != nil {
		t.Fatalf("list objects for update: %v", err)
	}
	if len(objects) != 1 || objects[0].ObjectKey != "docs/a.txt" {
		t.Fatalf("unexpected locked objects: %+v", objects)
	}
	if !sawUpdateLock {
		t.Fatal("expected SELECT query to include a FOR UPDATE clause")
	}
}

func TestHardDeleteByIDsDeletesOnlySelectedRows(t *testing.T) {
	db, err := gorm.Open(sqlite.Open("file:object-delete-ids?mode=memory&cache=shared"), &gorm.Config{})
	if err != nil {
		t.Fatalf("open test db: %v", err)
	}
	if err := db.AutoMigrate(&model.Object{}); err != nil {
		t.Fatalf("migrate objects: %v", err)
	}

	first := testRepositoryObject("bucket", "docs/a.txt")
	second := testRepositoryObject("bucket", "docs/b.txt")
	concurrent := testRepositoryObject("bucket", "docs/concurrent.txt")
	if err := db.Create([]*model.Object{first, second, concurrent}).Error; err != nil {
		t.Fatalf("create objects: %v", err)
	}

	repo := NewObjectRepository(db)
	deleted, err := repo.HardDeleteByIDs(context.Background(), []uint64{first.ID, second.ID})
	if err != nil {
		t.Fatalf("delete selected objects: %v", err)
	}
	if deleted != 2 {
		t.Fatalf("expected 2 deleted rows, got %d", deleted)
	}

	var remaining []model.Object
	if err := db.Order("id ASC").Find(&remaining).Error; err != nil {
		t.Fatalf("list remaining objects: %v", err)
	}
	if len(remaining) != 1 || remaining[0].ID != concurrent.ID {
		t.Fatalf("expected only concurrently added object to remain, got %+v", remaining)
	}

	deletedOne, err := repo.HardDeleteByID(context.Background(), concurrent.ID)
	if err != nil {
		t.Fatalf("delete selected object: %v", err)
	}
	if !deletedOne {
		t.Fatal("expected selected object to be deleted")
	}
}

func testRepositoryObject(bucketName string, objectKey string) *model.Object {
	return &model.Object{
		BucketName:       bucketName,
		ObjectKey:        objectKey,
		OriginalFilename: objectKey,
		StoragePath:      objectKey,
		ContentType:      "text/plain",
		ETag:             objectKey,
		Visibility:       model.VisibilityPrivate,
	}
}

func TestObjectKeyPrefixMatchesGoStringPrefix(t *testing.T) {
	db, err := gorm.Open(sqlite.Open(":memory:"), &gorm.Config{})
	if err != nil {
		t.Fatal(err)
	}
	if err := db.AutoMigrate(&model.Object{}); err != nil {
		t.Fatal(err)
	}
	maxRune := string(utf8.MaxRune)
	keys := []string{"Docs/a", "docs/a", "docs/a ", "docs/a b", "docs/á", "docs/a\u0301",
		"x%_!/?*", "x_a", "a\ud7ff", "a\ue000", "a" + maxRune + "b", "b", maxRune, maxRune + "a"}
	slices.Sort(keys)
	for _, key := range keys {
		if err := db.Create(testRepositoryObject("bucket", key)).Error; err != nil {
			t.Fatal(err)
		}
	}
	repo := NewObjectRepository(db)
	for _, prefix := range []string{"", "docs/", "docs/a ", "Docs/", "x%_!", "docs/á", "docs/a\u0301", "a\ud7ff", "a" + maxRune, maxRune} {
		var want []string
		for _, key := range keys {
			if strings.HasPrefix(key, prefix) {
				want = append(want, key)
			}
		}
		objects, err := repo.ListArchiveEntries(context.Background(), "bucket", prefix, len(keys))
		if err != nil {
			t.Fatalf("list prefix %q: %v", prefix, err)
		}
		var got []string
		for _, object := range objects {
			got = append(got, object.ObjectKey)
		}
		if !slices.Equal(got, want) {
			t.Errorf("prefix %q: got %q, want %q", prefix, got, want)
		}
	}
}
