package httpapi

import (
	"context"
	"encoding/json"
	"net/http"
	"testing"

	"github.com/chenbin3625/open-Xdownload/internal/config"
)

func TestLegacyTagsAndCollectionsRoutesAreRemoved(t *testing.T) {
	_, httpServer := newXAccountsTestServer(t)
	cases := []struct {
		method string
		path   string
	}{
		{http.MethodGet, "/api/tags"},
		{http.MethodPost, "/api/tags"},
		{http.MethodGet, "/api/collections"},
		{http.MethodPost, "/api/collections"},
		{http.MethodPut, "/api/tags/1"},
		{http.MethodDelete, "/api/collections/1"},
		{http.MethodPut, "/api/archive/tweets/9001/tags"},
		{http.MethodPut, "/api/library/downloads/1/tags"},
		{http.MethodPost, "/api/collections/1/items"},
	}
	for _, tc := range cases {
		resp := xAccountsRequest(t, httpServer, tc.method, tc.path, nil)
		if resp.StatusCode != http.StatusNotFound {
			t.Fatalf("%s %s status = %d, want 404", tc.method, tc.path, resp.StatusCode)
		}
	}
}

func TestConfigBundleOmitsRemovedTagsAndCollections(t *testing.T) {
	server, httpServer := newXAccountsTestServer(t)
	if _, err := server.store.UpdateConfig(context.Background(), config.AppConfig{DownloadDir: t.TempDir()}); err != nil {
		t.Fatal(err)
	}

	resp := xAccountsRequest(t, httpServer, http.MethodGet, "/api/maintenance/export-config", nil)
	body := readBodyString(t, resp)
	if resp.StatusCode != http.StatusOK {
		t.Fatalf("export status = %d body=%s", resp.StatusCode, body)
	}
	var exported map[string]json.RawMessage
	if err := json.Unmarshal([]byte(body), &exported); err != nil {
		t.Fatal(err)
	}
	for _, key := range []string{"tags", "collections"} {
		if _, ok := exported[key]; ok {
			t.Fatalf("exported config still contains %q: %s", key, body)
		}
	}

	oldBundle := map[string]any{
		"version":              1,
		"writeMetadataSidecar": true,
		"offlineThumbnails":    false,
		"schedules":            []any{},
		"tags":                 []any{},
		"collections":          []any{},
	}
	importResp := xAccountsRequest(t, httpServer, http.MethodPost, "/api/maintenance/import-config", oldBundle)
	if importResp.StatusCode != http.StatusOK {
		t.Fatalf("import old bundle status = %d body=%s", importResp.StatusCode, readBodyString(t, importResp))
	}
	result := decodeXAccountsBody[map[string]any](t, importResp)
	for _, key := range []string{"createdTags", "createdCollections"} {
		if _, ok := result[key]; ok {
			t.Fatalf("import result still contains %q: %v", key, result)
		}
	}
}
