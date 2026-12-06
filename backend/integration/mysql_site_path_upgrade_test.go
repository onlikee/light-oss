package integration_test

import (
	"context"
	"io"
	"strings"
	"testing"

	"light-oss/backend/internal/model"
	"light-oss/backend/internal/repository"
	"light-oss/backend/internal/service"
)

func TestMySQLSitePathUpgrade(t *testing.T) {
	dsn := newIsolatedMySQLDatabase(t)
	migration := newMigrator(t, dsn)
	if err := migration.Migrate(1); err != nil {
		t.Fatal(err)
	}
	run := newMigrationTestServer(t)
	root := t.TempDir()
	db := openGorm(t, dsn)
	graph := newSharedFilesystemServiceGraph(t, db, root)
	const bucket = "website"
	if err := db.Create(&model.Bucket{Name: bucket}).Error; err != nil {
		t.Fatal(err)
	}
	upload := func(key string) {
		t.Helper()
		_, err := graph.objects.Upload(context.Background(), service.UploadObjectInput{
			BucketName: bucket, ObjectKey: key, Body: strings.NewReader(key), Visibility: "public",
		})
		if err != nil {
			t.Fatal(err)
		}
	}
	site := func(prefix, index, errorPage string) model.Site {
		t.Helper()
		s := model.Site{BucketName: bucket, RootPrefix: prefix, IndexDocument: index, ErrorDocument: errorPage, Enabled: true}
		if err := db.Create(&s).Error; err != nil {
			t.Fatal(err)
		}
		return s
	}
	checkSite := func(s model.Site, prefix, index, errorPage string) {
		t.Helper()
		var got model.Site
		if err := db.First(&got, s.ID).Error; err != nil {
			t.Fatal(err)
		}
		if got.RootPrefix != prefix || got.IndexDocument != index || got.ErrorDocument != errorPage {
			t.Fatalf("site %d = (%q, %q, %q), want (%q, %q, %q)", s.ID, got.RootPrefix, got.IndexDocument, got.ErrorDocument, prefix, index, errorPage)
		}
	}
	runOK := func(action string) string {
		t.Helper()
		out, err := run(dsn, root, action)
		if err != nil {
			t.Fatalf("%s: %v\n%s", action, err, out)
		}
		return out
	}
	runAmbiguous := func(action string) {
		t.Helper()
		out, err := run(dsn, root, action)
		if err == nil || !strings.Contains(out, "ambiguous legacy path") {
			t.Fatalf("%s: expected ambiguity, got %v\n%s", action, err, out)
		}
	}
	upload("Straße/目录/%_/INDEX.html")
	upload("Straße/目录/%_/ERR/Échec.html")
	upload("Straße/目录/%_/image.png")
	s := site("STRASSE/目录/%_/", "index.html", "err/echec.html")
	missing := site("STRASSE/目录/%_/", "future.html", "")
	runOK("-repair-site-paths=check")
	checkSite(s, s.RootPrefix, s.IndexDocument, s.ErrorDocument)

	// A differently spelled sibling directory on v1 might have been served
	// through the same public prefix. Never silently detach its assets.
	upload("Split/a")
	upload("split/b")
	conflict := site("Split/", "a", "")
	runAmbiguous("-reconcile-storage-only")
	checkSite(s, s.RootPrefix, s.IndexDocument, s.ErrorDocument)
	v, dirty, err := migration.Version()
	if err != nil || v != 1 || dirty {
		t.Fatalf("failed preflight changed v1 migration state: %d %t %v", v, dirty, err)
	}
	if err := db.Delete(&conflict).Error; err != nil {
		t.Fatal(err)
	}

	runOK("-reconcile-storage-only")
	const canonicalRoot = "Straße/目录/%_/"
	checkSite(s, canonicalRoot, "INDEX.html", "ERR/Échec.html")
	checkSite(missing, canonicalRoot, "future.html", "")
	hosting := service.NewSiteService(repository.NewBucketRepository(db), repository.NewSiteRepository(db), graph.objects)
	repaired, err := hosting.Get(context.Background(), s.ID)
	if err != nil {
		t.Fatal(err)
	}
	for _, tc := range []struct {
		path, key string
		status    int
	}{{"/", "INDEX.html", 200}, {"/not-found", "ERR/Échec.html", 404}, {"/image.png", "image.png", 200}} {
		response, err := hosting.OpenContent(context.Background(), repaired, tc.path)
		if err != nil {
			t.Fatal(err)
		}
		content, readErr := io.ReadAll(response.Reader)
		closeErr := response.Reader.Close()
		if readErr != nil || closeErr != nil || response.StatusCode != tc.status || string(content) != canonicalRoot+tc.key {
			t.Fatalf("site path %q: status=%d body=%q, %v, %v", tc.path, response.StatusCode, content, readErr, closeErr)
		}
	}

	// On databases already upgraded, exact paths take priority and repair
	// requires opt-in. A failed apply must roll back other sites in the plan.
	legacy := site("STRASSE/目录/%_/", "index.html", "err/echec.html")
	upload("Choice")
	upload("CHOICE")
	exact := site("", "Choice", "")
	ambiguous := site("", "choice", "")
	runOK("-reconcile-storage-only")
	checkSite(legacy, legacy.RootPrefix, legacy.IndexDocument, legacy.ErrorDocument)
	runAmbiguous("-repair-site-paths=apply")
	checkSite(legacy, legacy.RootPrefix, legacy.IndexDocument, legacy.ErrorDocument)
	if err := db.Delete(&ambiguous).Error; err != nil {
		t.Fatal(err)
	}
	split := site("Split/", "a", "b")
	if output, err := run(dsn, root, "-repair-site-paths=apply"); err == nil || !strings.Contains(output, "outside site root") {
		t.Fatalf("inconsistent index/error roots: %v %s", err, output)
	}
	if err := db.Delete(&split).Error; err != nil {
		t.Fatal(err)
	}
	runOK("-repair-site-paths=check")
	checkSite(legacy, legacy.RootPrefix, legacy.IndexDocument, legacy.ErrorDocument)
	if err := migration.Migrate(13); err != nil {
		t.Fatal(err)
	}
	runOK("-repair-site-paths=apply")
	v, dirty, err = migration.Version()
	if err != nil || v != 13 || dirty {
		t.Fatalf("explicit repair changed migration state: %d %t %v", v, dirty, err)
	}
	checkSite(legacy, canonicalRoot, "INDEX.html", "ERR/Échec.html")
	checkSite(exact, "", "Choice", "")
	if out := runOK("-repair-site-paths=apply"); strings.Contains(out, "path repair plan") {
		t.Fatalf("repeated apply still scheduled updates: %s", out)
	}
}
