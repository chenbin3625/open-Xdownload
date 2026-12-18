package storage

// migrateDedup 保留旧版媒体库去重表结构，确保已有数据库升级/回滚时 schema 维持兼容。
// 去重清理功能本身已移除，新代码不再读写这些表。
func (s *Store) migrateDedup() error {
	_, err := s.db.Exec(`
CREATE TABLE IF NOT EXISTS media_file_hashes(
 path TEXT PRIMARY KEY,size INTEGER NOT NULL,mod_ns INTEGER NOT NULL,hash TEXT NOT NULL,checked_at DATETIME NOT NULL
);
CREATE TABLE IF NOT EXISTS media_dedup_scans(
 job_id INTEGER PRIMARY KEY REFERENCES jobs(id) ON DELETE CASCADE,status TEXT NOT NULL,phase TEXT NOT NULL DEFAULT 'listing',
 roots TEXT NOT NULL DEFAULT '',files INTEGER NOT NULL DEFAULT 0,candidates INTEGER NOT NULL DEFAULT 0,
 groups INTEGER NOT NULL DEFAULT 0,duplicate_files INTEGER NOT NULL DEFAULT 0,
 reclaimable_bytes INTEGER NOT NULL DEFAULT 0,freed_bytes INTEGER NOT NULL DEFAULT 0,
 started_at DATETIME NOT NULL,finished_at DATETIME,error TEXT NOT NULL DEFAULT ''
);
CREATE TABLE IF NOT EXISTS media_dedup_candidates(
 job_id INTEGER NOT NULL REFERENCES jobs(id) ON DELETE CASCADE,path TEXT NOT NULL,size INTEGER NOT NULL,
 mod_ns INTEGER NOT NULL,hash TEXT NOT NULL DEFAULT '',PRIMARY KEY(job_id,path)
);
CREATE INDEX IF NOT EXISTS idx_media_dedup_candidates_hash ON media_dedup_candidates(job_id,hash);
CREATE INDEX IF NOT EXISTS idx_media_dedup_candidates_unhashed ON media_dedup_candidates(job_id, size DESC, path) WHERE hash = '';
CREATE TABLE IF NOT EXISTS media_dedup_groups(
 id INTEGER PRIMARY KEY AUTOINCREMENT,job_id INTEGER NOT NULL REFERENCES jobs(id) ON DELETE CASCADE,
 hash TEXT NOT NULL,size INTEGER NOT NULL,kind TEXT NOT NULL,file_count INTEGER NOT NULL,
 reclaimable_bytes INTEGER NOT NULL,status TEXT NOT NULL DEFAULT 'pending',keep_path TEXT NOT NULL DEFAULT '',
 freed_bytes INTEGER NOT NULL DEFAULT 0,error TEXT NOT NULL DEFAULT '',created_at DATETIME NOT NULL
);
CREATE INDEX IF NOT EXISTS idx_media_dedup_groups_job ON media_dedup_groups(job_id,status,reclaimable_bytes DESC);
CREATE TABLE IF NOT EXISTS media_dedup_files(
 id INTEGER PRIMARY KEY AUTOINCREMENT,group_id INTEGER NOT NULL REFERENCES media_dedup_groups(id) ON DELETE CASCADE,
 path TEXT NOT NULL,aliases TEXT NOT NULL DEFAULT '[]',spellings TEXT NOT NULL DEFAULT '[]',size INTEGER NOT NULL,mod_ns INTEGER NOT NULL,
 download_refs INTEGER NOT NULL DEFAULT 0,asset_refs INTEGER NOT NULL DEFAULT 0,
 sample_download_id INTEGER NOT NULL DEFAULT 0,sample_tweet_id TEXT NOT NULL DEFAULT '',
 sample_username TEXT NOT NULL DEFAULT '',status TEXT NOT NULL DEFAULT 'present'
);
CREATE INDEX IF NOT EXISTS idx_media_dedup_files_group ON media_dedup_files(group_id);
CREATE INDEX IF NOT EXISTS idx_media_dedup_files_path ON media_dedup_files(path);
`)
	return err
}
