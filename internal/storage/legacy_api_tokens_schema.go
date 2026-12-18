package storage

// migrateAPITokens 保留旧版个人 API 令牌表结构，确保已有数据库升级/回滚时 schema 维持兼容。
// API 令牌与浏览器扩展功能本身已移除，新代码不再读写该表。
func (s *Store) migrateAPITokens() error {
	_, err := s.db.Exec(`
CREATE TABLE IF NOT EXISTS api_tokens (
  id INTEGER PRIMARY KEY AUTOINCREMENT,
  name TEXT NOT NULL,
  token_hash TEXT NOT NULL UNIQUE,
  token_prefix TEXT NOT NULL,
  scopes TEXT NOT NULL DEFAULT 'all',
  last_used_at DATETIME,
  expires_at DATETIME,
  created_at DATETIME NOT NULL
);
CREATE INDEX IF NOT EXISTS idx_api_tokens_hash ON api_tokens(token_hash);
`)
	return err
}
