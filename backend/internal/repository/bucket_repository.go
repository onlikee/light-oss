package repository

import (
	"context"
	"strings"

	"gorm.io/gorm"
	"gorm.io/gorm/clause"

	"light-oss/backend/internal/model"
)

type BucketRepository struct {
	db *gorm.DB
}

const bucketNameSearchLikeClause = "LOWER(name) LIKE ? ESCAPE '!'"

func NewBucketRepository(db *gorm.DB) *BucketRepository {
	return &BucketRepository{db: db}
}

func (r *BucketRepository) WithDB(db *gorm.DB) *BucketRepository {
	if db == nil {
		return r
	}

	return &BucketRepository{db: db}
}

func (r *BucketRepository) Create(ctx context.Context, bucket *model.Bucket) error {
	return writeError(r.db, r.db.WithContext(ctx).Create(bucket).Error)
}

func (r *BucketRepository) List(ctx context.Context, search string) ([]model.Bucket, error) {
	var buckets []model.Bucket

	query := r.db.WithContext(ctx).Model(&model.Bucket{})
	query = applyBucketSearchFilter(query, search)

	err := query.Order("created_at DESC").Find(&buckets).Error
	return buckets, err
}

func (r *BucketRepository) Exists(ctx context.Context, name string) (bool, error) {
	var count int64
	err := r.db.WithContext(ctx).Model(&model.Bucket{}).Where("name = ?", name).Count(&count).Error
	return count > 0, err
}

func (r *BucketRepository) LockByName(ctx context.Context, name string) (*model.Bucket, error) {
	var bucket model.Bucket
	err := r.db.WithContext(ctx).
		Clauses(clause.Locking{Strength: "UPDATE"}).
		Where("name = ?", name).
		First(&bucket).Error
	if err != nil {
		return nil, err
	}

	return &bucket, nil
}

func (r *BucketRepository) DeleteByName(ctx context.Context, name string) (bool, error) {
	result := r.db.WithContext(ctx).Where("name = ?", name).Delete(&model.Bucket{})
	return result.RowsAffected > 0, result.Error
}

func applyBucketSearchFilter(query *gorm.DB, search string) *gorm.DB {
	normalizedSearch := strings.ToLower(strings.TrimSpace(search))
	if normalizedSearch == "" {
		return query
	}

	return query.Where(bucketNameSearchLikeClause, likeContainsPattern(normalizedSearch))
}

func likeContainsPattern(value string) string {
	escaped := strings.NewReplacer("!", "!!", "%", "!%", "_", "!_").Replace(value)
	return "%" + escaped + "%"
}
