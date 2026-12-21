package storage

import (
	"context"
	"encoding/json"

	"github.com/chenbin3625/open-Xdownload/internal/config"
	"github.com/jmoiron/sqlx"
)

type sqlxContextSelector interface {
	SelectContext(ctx context.Context, dest any, query string, args ...any) error
}

func loadStorageDocumentsWith(ctx context.Context, q sqlxContextSelector) (map[int64]config.StorageDocument, error) {
	type versionRow struct {
		Version  int64  `db:"version"`
		Document string `db:"document"`
	}
	rows := []versionRow{}
	if err := q.SelectContext(ctx, &rows, `SELECT version,document FROM storage_versions ORDER BY version`); err != nil {
		return nil, err
	}
	documents := make(map[int64]config.StorageDocument, len(rows))
	for _, row := range rows {
		var document config.StorageDocument
		if err := json.Unmarshal([]byte(row.Document), &document); err != nil {
			return nil, err
		}
		document.Version = row.Version
		documents[row.Version] = document
	}
	return documents, nil
}

// loadStorageDocuments 在使用 s.reader() 查询时复用 s.storageVerCache，
// 避免重复读取与反序列化只追加不变的 storage_versions 文档。
func (s *Store) loadStorageDocuments(ctx context.Context, q sqlxContextSelector) (map[int64]config.StorageDocument, error) {
	if db, ok := q.(*sqlx.DB); !ok || db != s.reader() {
		return loadStorageDocumentsWith(ctx, q)
	}
	var versions []int64
	if err := q.SelectContext(ctx, &versions, `SELECT version FROM storage_versions ORDER BY version`); err != nil {
		return nil, err
	}
	documents := make(map[int64]config.StorageDocument, len(versions))
	var missing []int64
	s.storageVerMu.RLock()
	for _, version := range versions {
		if cached, ok := s.storageVerCache[version]; ok {
			documents[version] = cloneStorageDocument(cached)
		} else {
			missing = append(missing, version)
		}
	}
	s.storageVerMu.RUnlock()
	if len(missing) == 0 {
		return documents, nil
	}
	type versionRow struct {
		Version  int64  `db:"version"`
		Document string `db:"document"`
	}
	fetched := make([]config.StorageDocument, 0, len(missing))
	for start := 0; start < len(missing); start += deleteChunkSize {
		chunk := missing[start:min(start+deleteChunkSize, len(missing))]
		args := make([]any, len(chunk))
		for i, version := range chunk {
			args[i] = version
		}
		rows := []versionRow{}
		if err := q.SelectContext(ctx, &rows, `SELECT version,document FROM storage_versions WHERE version IN (`+sqlPlaceholders(len(chunk))+`) ORDER BY version`, args...); err != nil {
			return nil, err
		}
		for _, row := range rows {
			var document config.StorageDocument
			if err := json.Unmarshal([]byte(row.Document), &document); err != nil {
				return nil, err
			}
			document.Version = row.Version
			documents[row.Version] = document
			fetched = append(fetched, document)
		}
	}
	if len(fetched) > 0 {
		s.storageVerMu.Lock()
		if s.storageVerCache == nil {
			s.storageVerCache = make(map[int64]config.StorageDocument, len(fetched))
		}
		for _, document := range fetched {
			s.storageVerCache[document.Version] = cloneStorageDocument(document)
		}
		s.storageVerMu.Unlock()
	}
	return documents, nil
}
