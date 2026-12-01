package service

import (
	"container/heap"
	"context"
	"database/sql"
	"sort"
	"strings"

	"gorm.io/gorm"

	"light-oss/backend/internal/model"
	apperrors "light-oss/backend/internal/pkg/errors"
	"light-oss/backend/internal/repository"
)

const (
	folderMarkerFilename = ".light-oss-folder"
	defaultExplorerLimit = 100
	maxExplorerLimit     = 200
)

type FolderNode struct {
	Path       string
	Name       string
	ParentPath string
}

type ExplorerEntryType string

const (
	ExplorerEntryTypeDirectory ExplorerEntryType = "directory"
	ExplorerEntryTypeFile      ExplorerEntryType = "file"
)

type ExplorerSortBy string

const (
	ExplorerSortByName      ExplorerSortBy = "name"
	ExplorerSortBySize      ExplorerSortBy = "size"
	ExplorerSortByCreatedAt ExplorerSortBy = "created_at"
)

type ExplorerSortOrder string

const (
	ExplorerSortOrderAsc  ExplorerSortOrder = "asc"
	ExplorerSortOrderDesc ExplorerSortOrder = "desc"
)

type ExplorerEntry struct {
	Type    ExplorerEntryType
	Path    string
	Name    string
	IsEmpty bool
	Object  *model.Object
}

type ListExplorerEntriesInput struct {
	BucketName string
	Prefix     string
	Search     string
	Limit      int
	Cursor     string
	SortBy     string
	SortOrder  string
}

type ListExplorerEntriesOutput struct {
	Items      []ExplorerEntry
	NextCursor string
}

type CreateFolderInput struct {
	BucketName string
	Prefix     string
	Name       string
}

func (s *ObjectService) ListFolders(ctx context.Context, bucketName string) ([]FolderNode, error) {
	if err := ValidateBucketName(bucketName); err != nil {
		return nil, err
	}
	if err := s.ensureBucketExists(ctx, bucketName); err != nil {
		return nil, err
	}

	keys, err := s.objectRepo.ListActiveKeys(ctx, bucketName)
	if err != nil {
		return nil, apperrors.Wrap(500, "folder_list_failed", "failed to list folders", err)
	}

	folderMap := map[string]FolderNode{}
	for _, key := range keys {
		folderPath := folderPathFromObjectKey(key)
		if folderPath == "" {
			continue
		}
		addFolderHierarchy(folderMap, folderPath)
	}

	items := make([]FolderNode, 0, len(folderMap))
	for _, node := range folderMap {
		items = append(items, node)
	}

	sort.Slice(items, func(i, j int) bool {
		return items[i].Path < items[j].Path
	})

	return items, nil
}

func (s *ObjectService) ListExplorerEntries(ctx context.Context, input ListExplorerEntriesInput) (*ListExplorerEntriesOutput, error) {
	if err := ValidateBucketName(input.BucketName); err != nil {
		return nil, err
	}
	if err := ValidateFolderPrefix(input.Prefix); err != nil {
		return nil, err
	}
	if err := s.ensureBucketExists(ctx, input.BucketName); err != nil {
		return nil, err
	}

	limit := input.Limit
	if limit == 0 {
		limit = defaultExplorerLimit
	}
	if limit < 1 || limit > maxExplorerLimit {
		return nil, apperrors.New(400, "invalid_request", "limit must be between 1 and 200")
	}

	sortBy, err := normalizeExplorerSortBy(input.SortBy)
	if err != nil {
		return nil, apperrors.New(400, "invalid_request", "sort_by must be name, size, or created_at")
	}
	sortOrder, err := normalizeExplorerSortOrder(input.SortOrder)
	if err != nil {
		return nil, apperrors.New(400, "invalid_request", "sort_order must be asc or desc")
	}

	cursor, err := decodeExplorerCursor(input.Cursor)
	if err != nil {
		return nil, apperrors.New(400, "invalid_cursor", "cursor is invalid")
	}
	if cursor != nil && (cursor.SortBy != sortBy || cursor.SortOrder != sortOrder) {
		return nil, apperrors.New(400, "invalid_cursor", "cursor is invalid")
	}

	page := &explorerPage{
		entries:   make([]ExplorerEntry, 0, limit+1),
		limit:     limit + 1,
		search:    strings.ToLower(strings.TrimSpace(input.Search)),
		sortBy:    sortBy,
		sortOrder: sortOrder,
	}
	if cursor != nil {
		after := explorerCursorToEntry(cursor)
		page.after = &after
	}

	// The ordering projection and the returned object metadata must describe the
	// same versions, including when another request overwrites a selected file.
	err = s.gormDB.WithContext(ctx).Transaction(func(tx *gorm.DB) error {
		repo := s.objectRepo.WithDB(tx)
		if cursor == nil || cursor.Type == ExplorerEntryTypeDirectory {
			if err := repo.VisitExplorerDirectories(ctx, input.BucketName, input.Prefix, folderMarkerFilename, func(name string, empty bool) {
				page.consider(ExplorerEntry{
					Type:    ExplorerEntryTypeDirectory,
					Name:    name,
					Path:    input.Prefix + name + "/",
					IsEmpty: empty,
				})
			}); err != nil {
				return err
			}
		}
		// Directories sort before every file, regardless of the sort direction.
		if page.Len() < page.limit {
			if err := repo.VisitExplorerFiles(ctx, input.BucketName, input.Prefix, folderMarkerFilename, func(file *model.Object) {
				page.consider(ExplorerEntry{
					Type:   ExplorerEntryTypeFile,
					Name:   strings.TrimPrefix(file.ObjectKey, input.Prefix),
					Path:   file.ObjectKey,
					Object: file,
				})
			}); err != nil {
				return err
			}
		}
		sort.Sort(sort.Reverse(page))
		return loadExplorerPageMetadata(ctx, repo, input.BucketName, page.entries[:min(limit, page.Len())])
	}, &sql.TxOptions{Isolation: sql.LevelRepeatableRead, ReadOnly: true})
	if err != nil {
		return nil, apperrors.Wrap(500, "explorer_list_failed", "failed to list explorer entries", err)
	}

	nextCursor := ""
	if page.Len() > limit {
		nextCursor = encodeExplorerCursor(explorerCursorFromEntry(page.entries[limit-1], sortBy, sortOrder))
		page.entries = page.entries[:limit]
	}
	return &ListExplorerEntriesOutput{Items: page.entries, NextCursor: nextCursor}, nil
}

func loadExplorerPageMetadata(ctx context.Context, repo *repository.ObjectRepository, bucket string, entries []ExplorerEntry) error {
	keys := make([]string, 0, len(entries))
	for _, entry := range entries {
		if entry.Type == ExplorerEntryTypeFile {
			keys = append(keys, entry.Path)
		}
	}
	objects, err := repo.FindActiveByKeys(ctx, bucket, keys)
	if err != nil {
		return err
	}
	byKey := make(map[string]*model.Object, len(objects))
	for index := range objects {
		byKey[objects[index].ObjectKey] = &objects[index]
	}
	for index := range entries {
		entries[index].Object = byKey[entries[index].Path]
	}
	return nil
}

// A max heap retains the nearest limit+1 successors. Compare and filter in Go
// so Unicode name folding and cursors stay identical across database engines.
type explorerPage struct {
	entries   []ExplorerEntry
	limit     int
	search    string
	sortBy    ExplorerSortBy
	sortOrder ExplorerSortOrder
	after     *ExplorerEntry
}

func (p *explorerPage) Len() int { return len(p.entries) }
func (p *explorerPage) Less(i, j int) bool {
	return compareExplorerEntries(p.entries[i], p.entries[j], p.sortBy, p.sortOrder) > 0
}
func (p *explorerPage) Swap(i, j int)  { p.entries[i], p.entries[j] = p.entries[j], p.entries[i] }
func (p *explorerPage) Push(entry any) { p.entries = append(p.entries, entry.(ExplorerEntry)) }
func (p *explorerPage) Pop() any {
	last := p.entries[p.Len()-1]
	p.entries = p.entries[:p.Len()-1]
	return last
}

func (p *explorerPage) consider(entry ExplorerEntry) {
	if !matchesExplorerSearch(entry.Name, p.search) {
		return
	}
	if p.after != nil && compareExplorerEntries(entry, *p.after, p.sortBy, p.sortOrder) <= 0 {
		return
	}
	if p.Len() < p.limit {
		heap.Push(p, entry)
	} else if compareExplorerEntries(entry, p.entries[0], p.sortBy, p.sortOrder) < 0 {
		p.entries[0] = entry
		heap.Fix(p, 0)
	}
}
