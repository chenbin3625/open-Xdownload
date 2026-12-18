package storage

import (
	"context"
	"encoding/json"

	"github.com/chenbin3625/open-Xdownload/internal/config"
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
