package jobs

import (
	"context"
	"time"

	"github.com/chenbin3625/open-Xdownload/internal/config"
	"github.com/chenbin3625/open-Xdownload/internal/filestore"
	"github.com/chenbin3625/open-Xdownload/internal/parser"
	"github.com/chenbin3625/open-Xdownload/internal/storage"
	"github.com/chenbin3625/open-Xdownload/internal/xapi"
)

// 以下 helper 对应旧生产封装的测试兼容入口，内部统一转调现行生产实现。

func (m *Manager) downloadAssetMedia(ctx, saveCtx context.Context, job storage.Job, cfg config.AppConfig, document config.StorageDocument, mediaURL, tweetID string, photo bool, published time.Time, previewURLs ...string) (mediaDownloadResult, error) {
	return m.downloadMediaWithContext(ctx, saveCtx, job, cfg, mediaDownloadOptions{document: &document}, mediaURL, tweetID, "", "", photo, published, previewURLs...)
}

func (m *Manager) archiveTweets(ctx, saveCtx context.Context, job storage.Job, cfg config.AppConfig, user xapi.User, entity storage.UserEntity, dir string, tweets []parser.TweetData, updateDownloading func(message string)) (archiveStats, error) {
	return m.archiveTweetsWithSeen(ctx, saveCtx, job, cfg, user, entity, dir, tweets, updateDownloading, "")
}

func (m *Manager) collectArchiveMembers(ctx, saveCtx context.Context, job storage.Job, fetch func(string, string) (xapi.UserPage, error)) ([]xapi.User, error) {
	return m.collectArchiveMembersWithRecheck(ctx, saveCtx, job, nil, fetch)
}

func (m *Manager) ensureUserEntity(ctx context.Context, cfg config.AppConfig, user xapi.User) (storage.UserEntity, string, error) {
	target, err := filestore.New(cfg)
	if err != nil {
		return storage.UserEntity{}, "", err
	}
	return m.ensureUserEntityWithStore(ctx, target, user)
}

func (m *Manager) ensureUserEntityWithStore(ctx context.Context, target filestore.Store, user xapi.User) (storage.UserEntity, string, error) {
	document, err := m.store.GetStorageDocument(ctx)
	if err != nil {
		return storage.UserEntity{}, "", err
	}
	return m.ensureUserEntityWithDocument(ctx, target, document, user)
}

func (m *Manager) ensureUserLink(ctx context.Context, cfg config.AppConfig, listEntity storage.ListEntity, user xapi.User, targetDir string) error {
	target, err := filestore.New(cfg)
	if err != nil {
		return err
	}
	return m.ensureUserLinkWithStore(ctx, target, listEntity, user, targetDir)
}
