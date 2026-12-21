package xclient

import (
	"net/http"
	"testing"

	"github.com/chenbin3625/open-Xdownload/internal/httpx"
)

func TestPruneProxiesRemovesCachedAccountTransports(t *testing.T) {
	accountTransports.Lock()
	saved := accountTransports.items
	accountTransports.items = make(map[string]*cachedAccountTransport)
	accountTransports.items[""] = &cachedAccountTransport{transport: &http.Transport{}}
	accountTransports.items["http://stale-proxy.invalid:8080"] = &cachedAccountTransport{transport: &http.Transport{}}
	accountTransports.items["http://active-proxy.invalid:8080"] = &cachedAccountTransport{transport: &http.Transport{}}
	accountTransports.Unlock()
	t.Cleanup(func() {
		accountTransports.Lock()
		accountTransports.items = saved
		accountTransports.Unlock()
	})

	httpx.PruneProxies([]string{"http://active-proxy.invalid:8080"})

	accountTransports.Lock()
	defer accountTransports.Unlock()
	if _, ok := accountTransports.items[""]; !ok {
		t.Fatal("direct key must be preserved")
	}
	if _, ok := accountTransports.items["http://stale-proxy.invalid:8080"]; ok {
		t.Fatal("stale proxy transport should be pruned")
	}
	if _, ok := accountTransports.items["http://active-proxy.invalid:8080"]; !ok {
		t.Fatal("active proxy transport should be preserved")
	}
}
