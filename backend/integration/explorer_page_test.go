package integration_test

import (
	"context"
	"fmt"
	"path/filepath"
	"slices"
	"testing"
	"time"

	"github.com/glebarez/sqlite"
	"gorm.io/gorm"

	"light-oss/backend/internal/model"
	"light-oss/backend/internal/repository"
	"light-oss/backend/internal/service"
)

func TestExplorerPageProjection(t *testing.T) {
	t.Run("SQLite", func(t *testing.T) {
		db, err := gorm.Open(sqlite.Open(filepath.Join(t.TempDir(), "explorer.db")))
		if err != nil {
			t.Fatal(err)
		}
		if err := db.AutoMigrate(&model.Bucket{}, &model.Object{}); err != nil {
			t.Fatal(err)
		}
		checkExplorerPageProjection(t, db)
	})
	t.Run("MySQL", func(t *testing.T) {
		dsn := newIsolatedMySQLDatabase(t)
		if err := newMigrator(t, dsn).Up(); err != nil {
			t.Fatal(err)
		}
		checkExplorerPageProjection(t, openGorm(t, dsn))
	})
}

func checkExplorerPageProjection(t *testing.T, db *gorm.DB) {
	t.Helper()
	const bucket = "page-test"
	const prefix = "仓_%!/"
	ctx := context.Background()
	buckets := repository.NewBucketRepository(db)
	objects := repository.NewObjectRepository(db)
	svc := service.NewObjectService(db, buckets, objects, nil, nil, nil)
	if err := buckets.Create(ctx, &model.Bucket{Name: bucket}); err != nil {
		t.Fatal(err)
	}

	created := time.Date(2026, 1, 1, 1, 2, 3, 0, time.UTC)
	var fixtures []model.Object
	add := func(key string, size int64, date time.Time) {
		fixtures = append(fixtures, model.Object{BucketName: bucket, ObjectKey: key,
			Size: size, OriginalFilename: key, ContentType: "text/plain", StoragePath: "body",
			ETag: "etag", Visibility: model.VisibilityPrivate, CreatedAt: date, UpdatedAt: date})
	}
	add(prefix+".light-oss-folder", 0, created)
	add(prefix+"Ä/.light-oss-folder", 0, created)
	add(prefix+"Ä", 1, created)
	add(prefix+"ä", 1, created)
	add(prefix+"B", 2, created.Add(time.Minute))
	add(prefix+"ä/.light-oss-folder", 0, created)
	add("仓AAA/outside", 0, created)
	for i := 0; i < 2000; i++ {
		add(fmt.Sprintf("%sä/deep/%04d", prefix, i), 2, created)
	}
	if err := db.CreateInBatches(fixtures, 100).Error; err != nil {
		t.Fatal(err)
	}

	// Doubling the descendants under "ä" cannot increase either projection's
	// result count. Only immediate names and direct files are sent to Go.
	directories := map[string]bool{}
	if err := objects.VisitExplorerDirectories(ctx, bucket, prefix, ".light-oss-folder", func(name string, empty bool) {
		directories[name] = empty
	}); err != nil {
		t.Fatal(err)
	}
	if len(directories) != 2 || !directories["Ä"] || directories["ä"] {
		t.Fatalf("wrong directory projection: %v", directories)
	}
	var directFiles int
	if err := objects.VisitExplorerFiles(ctx, bucket, prefix, ".light-oss-folder", func(*model.Object) {
		directFiles++
	}); err != nil || directFiles != 3 {
		t.Fatalf("direct files = %d, error = %v", directFiles, err)
	}
	var loadedMetadata int
	if err := db.Callback().Query().After("gorm:query").Register("test:count-page-metadata", func(tx *gorm.DB) {
		if _, ok := tx.Statement.Dest.(*[]model.Object); ok {
			loadedMetadata += int(tx.RowsAffected)
		}
	}); err != nil {
		t.Fatal(err)
	}
	for _, tc := range []struct {
		sort, order, search string
		want                []string
	}{
		{"name", "asc", "", []string{"Ä/", "ä/", "B", "Ä", "ä"}},
		{"name", "desc", "", []string{"ä/", "Ä/", "ä", "Ä", "B"}},
		{"size", "asc", "", []string{"Ä/", "ä/", "Ä", "ä", "B"}},
		{"size", "desc", "", []string{"ä/", "Ä/", "B", "ä", "Ä"}},
		{"created_at", "asc", "", []string{"Ä/", "ä/", "Ä", "ä", "B"}},
		{"created_at", "desc", "", []string{"ä/", "Ä/", "B", "ä", "Ä"}},
		{"name", "asc", " Ä ", []string{"Ä/", "ä/", "Ä", "ä"}},
	} {
		t.Run(tc.sort+"_"+tc.order+"_"+tc.search, func(t *testing.T) {
			var paths []string
			var cursor string
			for {
				loadedMetadata = 0
				page, err := svc.ListExplorerEntries(ctx, service.ListExplorerEntriesInput{
					BucketName: bucket, Prefix: prefix, Limit: 1, Cursor: cursor,
					SortBy: tc.sort, SortOrder: tc.order, Search: tc.search,
				})
				if err != nil {
					t.Fatal(err)
				}
				if len(page.Items) != 1 || len(paths) >= len(tc.want) {
					t.Fatalf("unexpected page after %v: %+v", paths, page)
				}
				entry := page.Items[0]
				paths = append(paths, entry.Path[len(prefix):])
				if entry.Type == service.ExplorerEntryTypeFile {
					if loadedMetadata != 1 || entry.Object == nil || entry.Object.ETag != "etag" || entry.Object.ObjectKey != entry.Path {
						t.Fatalf("file page read %d metadata rows, entry = %+v", loadedMetadata, entry)
					}
				} else if loadedMetadata != 0 || entry.IsEmpty != (entry.Name == "Ä") {
					t.Fatalf("directory page read %d metadata rows, entry = %+v", loadedMetadata, entry)
				}
				cursor = page.NextCursor
				if cursor == "" {
					break
				}
			}
			if !slices.Equal(tc.want, paths) {
				t.Fatalf("paths = %v, want %v", paths, tc.want)
			}
		})
	}
}
