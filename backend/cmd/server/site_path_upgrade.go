package main

import (
	"context"
	"database/sql"
	"errors"
	"fmt"
	"log"
	"regexp"
	"strings"
	"unicode/utf8"

	"github.com/golang-migrate/migrate/v4/database"
)

// V1 needs its original collation while recovering canonical site paths.
// Serialize this preflight with other application starts and migration DDL.
// Applying the same plan again after a crash is harmless.
func prepareSitePathUpgrade(ctx context.Context, conn *sql.Conn, driver database.Driver, action string) (resultErr error) {
	if err := driver.Lock(); err != nil {
		return err
	}
	defer func() { resultErr = errors.Join(resultErr, driver.Unlock()) }()
	if err := checkMigrationLineage(ctx, conn); err != nil {
		return err
	}
	version, dirty, err := driver.Version()
	if err != nil {
		return err
	}
	if action == "" && (version != 1 || dirty) {
		return nil // Up handles dirty versions after acquiring its lock.
	}
	if dirty || version != 1 && version != 13 && version != 14 {
		return fmt.Errorf("site path repair requires a clean v1, v13 or v14 database (version=%d, dirty=%t)", version, dirty)
	}
	return repairSitePaths(ctx, conn, version == 1, action != "check")
}

type legacySitePaths struct {
	root, index, errorPage string
}

var mysqlIdentifier = regexp.MustCompile(`^[a-zA-Z0-9_]+$`)

// Before v13 the column has its original collation. Following v13 the
// objects table still has the default the v1 column inherited. Only
// server-supplied, identifier-validated names are used in SQL expressions.
func legacySiteEquality(ctx context.Context, tx *sql.Tx, original bool) (string, error) {
	var charset, collation string
	query := `SELECT c.character_set_name, c.collation_name
		FROM information_schema.tables t JOIN information_schema.collations c ON c.collation_name = t.table_collation
		WHERE t.table_schema = DATABASE() AND t.table_name = 'objects'`
	if original {
		query = `SELECT character_set_name, collation_name FROM information_schema.columns
			WHERE table_schema = DATABASE() AND table_name = 'objects' AND column_name = 'object_key'`
	}
	if err := tx.QueryRowContext(ctx, query).Scan(&charset, &collation); err != nil {
		return "", err
	}
	if !mysqlIdentifier.MatchString(charset) || !mysqlIdentifier.MatchString(collation) {
		return "", fmt.Errorf("invalid legacy character set or collation: %q, %q", charset, collation)
	}
	// Require a lossless conversion of both sides: a post-v13 Unicode key
	// unrepresentable in the old charset must not become an alias for "?".
	return fmt.Sprintf(`CONVERT(candidate USING %s) COLLATE %s = CONVERT(? USING %s) COLLATE %s
		AND BINARY CONVERT(CONVERT(candidate USING %s) USING utf8mb4) = BINARY candidate
		AND BINARY CONVERT(CONVERT(? USING %s) USING utf8mb4) = BINARY CONVERT(? USING utf8mb4)`,
		charset, collation, charset, collation, charset, charset), nil
}

// Prefix boundaries are counted in path components, not bytes or characters:
// strings of different lengths can compare equal in the legacy collation.
func legacyPathMatch(ctx context.Context, tx *sql.Tx, equality, bucket, key string, directory, original bool) (string, error) {
	if !directory {
		// On v1 the unique bucket/key index implements the original lookup
		// (including aliases). On v13+ the same index first finds exact keys.
		var indexed string
		err := tx.QueryRowContext(ctx, `SELECT object_key FROM objects WHERE bucket_name = ? AND object_key = ?`, bucket, key).Scan(&indexed)
		switch {
		case err == nil:
			return indexed, nil
		case !errors.Is(err, sql.ErrNoRows):
			return "", err
		case original:
			return "", nil
		}
	}
	source := `SELECT CONVERT(object_key USING utf8mb4) AS candidate FROM objects WHERE bucket_name = ?`
	args := []any{bucket}
	if directory {
		if key == "" {
			return "", nil
		}
		if !strings.HasSuffix(key, "/") {
			return "", fmt.Errorf("stored site root %q does not end in a slash", key)
		}
		depth := strings.Count(key, "/")
		source = `SELECT CONVERT(CONCAT(SUBSTRING_INDEX(object_key, '/', ?), '/') USING utf8mb4) AS candidate
			FROM objects WHERE bucket_name = ? AND CHAR_LENGTH(object_key) - CHAR_LENGTH(REPLACE(object_key, '/', '')) >= ?`
		args = []any{depth, bucket, depth}
	}
	// DISTINCT is byte-exact even when the source table is case-insensitive.
	// Return the exact spelling first and at most one alternative when present.
	query := `SELECT DISTINCT BINARY candidate AS spelling FROM (` + source + `) AS candidates WHERE
		(BINARY candidate = BINARY CONVERT(? USING utf8mb4) OR (` + equality + `))
		ORDER BY spelling = BINARY CONVERT(? USING utf8mb4) DESC, spelling LIMIT 2`
	args = append(args, key, key, key, key, key)
	rows, err := tx.QueryContext(ctx, query, args...)
	if err != nil {
		return "", err
	}
	defer rows.Close()
	var found []string
	for rows.Next() {
		var spelling string
		if err := rows.Scan(&spelling); err != nil {
			return "", err
		}
		found = append(found, spelling)
	}
	if err := rows.Err(); err != nil {
		return "", err
	}
	switch {
	case len(found) == 0:
		return "", nil
	case len(found) == 1:
		return found[0], nil
	case found[0] == key && !(directory && original):
		return key, nil
	default:
		return "", fmt.Errorf("ambiguous legacy path %q matches %q and %q", key, found[0], found[1])
	}
}

func canonicalSitePaths(ctx context.Context, tx *sql.Tx, equality, bucket string, current legacySitePaths, original bool) (legacySitePaths, error) {
	next := current
	root, err := legacyPathMatch(ctx, tx, equality, bucket, current.root, true, original)
	if err != nil {
		return next, err
	}
	if root != "" {
		next.root = root
	}
	for _, doc := range []*string{&next.index, &next.errorPage} {
		if *doc == "" {
			continue
		}
		match, err := legacyPathMatch(ctx, tx, equality, bucket, current.root+*doc, false, original)
		if err != nil {
			return next, err
		}
		if match == "" {
			continue // Configured targets may be uploaded after creating a site.
		}
		relative, ok := strings.CutPrefix(match, next.root)
		if !ok || relative == "" {
			return next, fmt.Errorf("document %q resolves to %q outside site root %q", *doc, match, next.root)
		}
		if utf8.RuneCountInString(relative) > 255 {
			return next, fmt.Errorf("canonical document %q exceeds the site document column length", relative)
		}
		*doc = relative
	}
	return next, nil
}

func repairSitePaths(ctx context.Context, conn *sql.Conn, original, apply bool) error {
	tx, err := conn.BeginTx(ctx, &sql.TxOptions{Isolation: sql.LevelRepeatableRead, ReadOnly: !apply})
	if err != nil {
		return err
	}
	defer tx.Rollback()
	equality, err := legacySiteEquality(ctx, tx, original)
	if err != nil {
		return err
	}
	var id uint64
	for {
		var current legacySitePaths
		var bucket string
		err := tx.QueryRowContext(ctx, `SELECT id, bucket_name, root_prefix, index_document, error_document
			FROM sites WHERE id > ? ORDER BY id LIMIT 1`, id).Scan(&id, &bucket, &current.root, &current.index, &current.errorPage)
		if errors.Is(err, sql.ErrNoRows) {
			break
		}
		if err != nil {
			return err
		}
		next, err := canonicalSitePaths(ctx, tx, equality, bucket, current, original)
		if err != nil {
			return fmt.Errorf("check legacy paths for site %d: %w", id, err)
		}
		if next == current {
			continue
		}
		log.Printf("site %d path repair plan: root %q -> %q, index %q -> %q, error %q -> %q",
			id, current.root, next.root, current.index, next.index, current.errorPage, next.errorPage)
		if apply {
			result, err := tx.ExecContext(ctx, `UPDATE sites SET root_prefix = ?, index_document = ?, error_document = ?
				WHERE id = ? AND bucket_name = ?
				AND BINARY CONVERT(root_prefix USING utf8mb4) = BINARY CONVERT(? USING utf8mb4)
				AND BINARY CONVERT(index_document USING utf8mb4) = BINARY CONVERT(? USING utf8mb4)
				AND BINARY CONVERT(error_document USING utf8mb4) = BINARY CONVERT(? USING utf8mb4)`,
				next.root, next.index, next.errorPage, id, bucket, current.root, current.index, current.errorPage)
			if err != nil {
				return fmt.Errorf("update paths for site %d: %w", id, err)
			}
			count, err := result.RowsAffected()
			if err != nil {
				return err
			}
			if count != 1 {
				return fmt.Errorf("site %d changed during path repair; rerun the check", id)
			}
		}
	}
	return tx.Commit()
}
