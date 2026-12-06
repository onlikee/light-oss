package repository

import (
	"context"
	"unicode/utf8"

	"gorm.io/gorm"

	"light-oss/backend/internal/model"
)

func (r *ObjectRepository) explorerPrefix(ctx context.Context, bucket, prefix string) *gorm.DB {
	query := r.db.WithContext(ctx).Model(&model.Object{}).Where("bucket_name = ?", bucket)
	return applyObjectKeyPrefixFilter(query, prefix)
}

// VisitExplorerDirectories groups descendants by immediate child in SQL. An
// explicit directory is empty only when its sole descendant is its own marker.
func (r *ObjectRepository) VisitExplorerDirectories(ctx context.Context, bucket, prefix, marker string, visit func(string, bool)) error {
	// SUBSTR counts characters in both MySQL and SQLite, even for multibyte prefixes.
	keys := r.explorerPrefix(ctx, bucket, prefix).
		Select("SUBSTR(object_key, ?) AS relative_key", utf8.RuneCountInString(prefix)+1)
	children := r.db.WithContext(ctx).Table("(?) AS keys_in_folder", keys).
		Select("SUBSTR(relative_key, 1, INSTR(relative_key, '/') - 1) AS child_name, SUBSTR(relative_key, INSTR(relative_key, '/') + 1) AS remainder").
		Where("INSTR(relative_key, '/') > 0")
	rows, err := r.db.WithContext(ctx).Table("(?) AS descendants", children).
		Select("child_name, MIN(CASE WHEN remainder = ? THEN 1 ELSE 0 END)", marker).
		Group("child_name").Rows()
	if err != nil {
		return err
	}
	defer rows.Close()
	for rows.Next() {
		var name string
		var empty bool
		if err := rows.Scan(&name, &empty); err != nil {
			return err
		}
		visit(name, empty)
	}
	return rows.Err()
}

// VisitExplorerFiles streams only the direct files' ordering fields. The
// caller fetches complete metadata for the selected page in the same snapshot.
func (r *ObjectRepository) VisitExplorerFiles(ctx context.Context, bucket, prefix, marker string, visit func(*model.Object)) error {
	rows, err := r.explorerPrefix(ctx, bucket, prefix).
		Select("object_key, size, created_at").
		Where("INSTR(SUBSTR(object_key, ?), '/') = 0 AND object_key <> ?", utf8.RuneCountInString(prefix)+1, prefix+marker).
		Rows()
	if err != nil {
		return err
	}
	defer rows.Close()
	for rows.Next() {
		var file model.Object
		if err := rows.Scan(&file.ObjectKey, &file.Size, &file.CreatedAt); err != nil {
			return err
		}
		visit(&file)
	}
	return rows.Err()
}
