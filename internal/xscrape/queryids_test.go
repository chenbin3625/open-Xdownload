package xscrape

import (
	"context"
	"net/http"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/chenbin3625/open-Xdownload/internal/xapi"
)

func TestQueryIDRewritePrecedence(t *testing.T) {
	table := queryIDTable{ids: map[string]string{"UserMedia": "discoveredUserMedia1"}}
	if got, want := table.rewrite(xapi.UserMediaPath), xapi.GraphQLPath("discoveredUserMedia1", "UserMedia"); got != want {
		t.Fatalf("rewrite = %q, want %q", got, want)
	}
	table.ids["UserPhotoTimeline"] = "discoveredPhoto1"
	if got, want := table.rewrite(xapi.UserPhotoTimelinePath), xapi.GraphQLPath("discoveredPhoto1", "UserPhotoTimeline"); got != want {
		t.Fatalf("photo rewrite = %q, want %q", got, want)
	}
	table.ids["UserVideoTimeline"] = "discoveredVideo1"
	if got, want := table.rewrite(xapi.UserVideoTimelinePath), xapi.GraphQLPath("discoveredVideo1", "UserVideoTimeline"); got != want {
		t.Fatalf("video rewrite = %q, want %q", got, want)
	}
	if got := table.rewrite("/i/api/1.1/account/multi/list.json"); got != "/i/api/1.1/account/multi/list.json" {
		t.Fatalf("non-graphql path changed: %q", got)
	}

	t.Setenv("OPEN_XDOWNLOAD_TWEET_RESULT_QUERY_ID", "envTweetResultId1")
	table.ids["TweetResultByRestId"] = "discoveredTweetId1"
	path := xapi.TweetResultPath()
	if got := table.rewrite(path); got != path {
		t.Fatalf("env override was rewritten: %q -> %q", path, got)
	}

	table.ids["UserByRestId"] = ""
	if got := table.rewrite(xapi.UserByRestIDPath); got != xapi.UserByRestIDPath {
		t.Fatalf("builtin fallback changed: %q", got)
	}
}

func TestScanQueryIDsPairsNearestOperation(t *testing.T) {
	ids := map[string]string{}
	scanQueryIDs([]byte(`var a={operationName:"UserMedia",queryId:"mediaQueryId1",other:1};var b={queryId:"otherQueryId1",operationName:"UnknownOperation"};`), ids)
	if ids["UserMedia"] != "mediaQueryId1" {
		t.Fatalf("ids = %v", ids)
	}
	if _, ok := ids["UnknownOperation"]; ok {
		t.Fatalf("unrelated operation was recorded: %v", ids)
	}

	ids = map[string]string{}
	scanQueryIDs([]byte(`{queryId:"listingQueryId1",operationName:"ListMembers"}`), ids)
	if ids["ListMembers"] != "listingQueryId1" {
		t.Fatalf("reverse order ids = %v", ids)
	}

	ids = map[string]string{}
	scanQueryIDs([]byte(`{queryId:"short",operationName:"Following"}`), ids)
	if len(ids) != 0 {
		t.Fatalf("invalid query id length was accepted: %v", ids)
	}
}

func TestScriptURLsOnlyKeepsXHosts(t *testing.T) {
	html := `<script src="https://abs.twimg.com/responsive-web/client-web/main.abc.js"></script>
		<script src="https://evil.example/app.js"></script>
		<script src="/local.js"></script>
		<script src="https://x.com/app.js"></script>`
	scripts := scriptURLs([]byte(html), "https://x.com/")
	if len(scripts) != 3 {
		t.Fatalf("scripts = %v", scripts)
	}
	for _, script := range scripts {
		if strings.Contains(script, "evil.example") || !strings.HasSuffix(script, ".js") {
			t.Fatalf("unexpected script %q", script)
		}
	}
}

func TestDiscoverQueryIDsFromHomeAndScript(t *testing.T) {
	h := newHarness(t, func(h *testHarness, w http.ResponseWriter, r *http.Request) {
		switch r.URL.Path {
		case "/":
			writeJSON(w, http.StatusOK, `<html><script src="/static/app.js"></script></html>`)
		case "/static/app.js":
			w.Header().Set("Content-Type", "application/javascript")
			_, _ = w.Write([]byte(`e.exports={queryId:"discoveredMedia1",operationName:"UserMedia"};`))
		default:
			w.WriteHeader(http.StatusNotFound)
		}
	})
	ids, err := discoverQueryIDs(context.Background(), h.engine, "")
	if err != nil {
		t.Fatal(err)
	}
	if ids["UserMedia"] != "discoveredMedia1" {
		t.Fatalf("ids = %v", ids)
	}
}

func TestRefreshFor404IsRateLimited(t *testing.T) {
	var homeRequests int
	h := newHarness(t, func(h *testHarness, w http.ResponseWriter, r *http.Request) {
		if r.URL.Path == "/" {
			homeRequests++
			writeJSON(w, http.StatusOK, `<html></html>`)
			return
		}
		w.WriteHeader(http.StatusNotFound)
	})
	table := &queryIDTable{last404At: h.clock.Now()}
	if table.refreshFor404(context.Background(), h.engine, "") {
		t.Fatal("refresh within the 10 minute window should be skipped")
	}
	if homeRequests != 0 {
		t.Fatalf("home requests = %d, want 0", homeRequests)
	}

	h.clock.Advance(11 * 60 * time.Second)
	table.refreshFor404(context.Background(), h.engine, "")
	if homeRequests != 1 {
		t.Fatalf("home requests = %d, want 1 after the window", homeRequests)
	}
}

func TestEnvQueryIDOverride(t *testing.T) {
	t.Setenv("OPEN_XDOWNLOAD_TWEET_RESULT_QUERY_ID", "")
	t.Setenv("OPEN_XDOWNLOAD_USER_TWEETS_QUERY_ID", "")
	if envQueryIDOverride("TweetResultByRestId") || envQueryIDOverride("UserTweets") || envQueryIDOverride("UserOriginalsTimeline") {
		t.Fatal("empty env values must not count as overrides")
	}
	t.Setenv("OPEN_XDOWNLOAD_USER_TWEETS_QUERY_ID", "abc")
	if !envQueryIDOverride("UserTweets") || !envQueryIDOverride("UserOriginalsTimeline") || envQueryIDOverride("UserMedia") {
		t.Fatal("unexpected env override classification")
	}
}

func TestScriptURLsRejectsInsecureSchemeAndNonStandardPorts(t *testing.T) {
	html := `<script src="http://x.com/a.js"></script>
		<script src="http://abs.twimg.com/b.js"></script>
		<script src="https://x.com:8443/c.js"></script>
		<script src="https://abs.twimg.com:8443/d.js"></script>
		<script src="https://abs.twimg.com/responsive-web/client-web/ok.js"></script>`
	scripts := scriptURLs([]byte(html), "https://x.com/")
	if len(scripts) != 1 || scripts[0] != "https://abs.twimg.com/responsive-web/client-web/ok.js" {
		t.Fatalf("scripts = %v, want only https default port", scripts)
	}
}

func TestEnsureFreshSurvivesCallerCancel(t *testing.T) {
	gate := make(chan struct{})
	started := make(chan struct{})
	var startOnce sync.Once
	h := newHarness(t, func(h *testHarness, w http.ResponseWriter, r *http.Request) {
		if r.URL.Path == "/" {
			startOnce.Do(func() { close(started) })
			<-gate
			writeJSON(w, http.StatusOK, `<html><script>var a={operationName:"UserMedia",queryId:"ensureFreshId123"}</script></html>`)
			return
		}
		w.WriteHeader(http.StatusNotFound)
	})
	table := &queryIDTable{}

	callerCtx, cancelCaller := context.WithCancel(context.Background())
	table.ensureFresh(callerCtx, h.engine, "")
	<-started
	cancelCaller()

	// Join via refreshFor404 as another waiter, then release gate.
	waiterDone := make(chan bool, 1)
	go func() {
		waiterDone <- table.refreshFor404(context.Background(), h.engine, "")
	}()
	time.Sleep(20 * time.Millisecond)
	close(gate)

	if ok := <-waiterDone; !ok {
		t.Fatal("expected waiter to observe successful discovery after caller canceled")
	}
	if got := table.operationID("UserMedia"); got != "ensureFreshId123" {
		t.Fatalf("UserMedia queryId = %q, want ensureFreshId123", got)
	}
	table.mu.Lock()
	fetched := !table.fetchedAt.IsZero()
	table.mu.Unlock()
	if !fetched {
		t.Fatal("expected fetchedAt to be recorded after caller canceled")
	}
}

func TestRefreshFor404WaiterJoinsInflightDiscoveryAndSurvivesLeaderCancel(t *testing.T) {
	gate := make(chan struct{})
	var gateOnce sync.Once
	h := newHarness(t, func(h *testHarness, w http.ResponseWriter, r *http.Request) {
		if r.URL.Path == "/" {
			gateOnce.Do(func() { <-gate })
			writeJSON(w, http.StatusOK, `<html><script>var a={operationName:"UserMedia",queryId:"freshMediaId123"}</script></html>`)
			return
		}
		w.WriteHeader(http.StatusNotFound)
	})
	table := &queryIDTable{}

	leaderCtx, cancelLeader := context.WithCancel(context.Background())
	leaderDone := make(chan bool, 1)
	go func() {
		leaderDone <- table.refreshFor404(leaderCtx, h.engine, "")
	}()
	time.Sleep(30 * time.Millisecond)

	waiterDone := make(chan bool, 1)
	go func() {
		waiterDone <- table.refreshFor404(context.Background(), h.engine, "")
	}()
	time.Sleep(30 * time.Millisecond)

	cancelLeader()
	if got := <-leaderDone; got {
		t.Fatal("canceled leader should return false")
	}
	close(gate)
	if got := <-waiterDone; !got {
		t.Fatal("waiter should succeed after leader canceled")
	}
	if got := table.operationID("UserMedia"); got != "freshMediaId123" {
		t.Fatalf("UserMedia queryId = %q, want freshMediaId123", got)
	}
}

func TestScanRelayQueryIDsParsesNewBundleAndRespectsAllowlist(t *testing.T) {
	ids := map[string]string{}
	scanRelayQueryIDs([]byte("params:{id:`JPHh5YxR8-2_Y5zRE0FHrQ`,metadata:{},name:`UserOriginalsTimeline`,operationKind:`query`,text:null}"), ids)
	if ids["UserOriginalsTimeline"] != "JPHh5YxR8-2_Y5zRE0FHrQ" {
		t.Fatalf("ids = %v", ids)
	}
	// 同名新 x-web 操作（UserByScreenName）的变量/响应契约与 responsive-web 不同，
	// 不能覆盖内置 queryId。
	scanRelayQueryIDs([]byte("params:{id:`gFItwaarqCVk6mXBeVywRA`,metadata:{},name:`UserByScreenName`,operationKind:`query`}"), ids)
	if _, ok := ids["UserByScreenName"]; ok {
		t.Fatalf("unexpected overwrite for UserByScreenName: %v", ids)
	}
	ids = map[string]string{}
	scanRelayQueryIDs([]byte(`params:{id:"Rmw8uYjnKGzhFtcqQVlvRQ",metadata:{},name:"UserOriginalsTimeline"}`), ids)
	if ids["UserOriginalsTimeline"] != "Rmw8uYjnKGzhFtcqQVlvRQ" {
		t.Fatalf("double-quote relay params not parsed: %v", ids)
	}
	ids = map[string]string{}
	scanRelayQueryIDs([]byte("params:{id:`2pYYeC3MBq5qhG_Xl6PsZw`,metadata:{},name:`UserPhotoTimeline`,operationKind:`query`}"), ids)
	scanRelayQueryIDs([]byte("params:{id:`lY-ZPVeACOA3-6jxhfq17w`,metadata:{},name:`UserVideoTimeline`,operationKind:`query`}"), ids)
	if ids["UserPhotoTimeline"] != "2pYYeC3MBq5qhG_Xl6PsZw" || ids["UserVideoTimeline"] != "lY-ZPVeACOA3-6jxhfq17w" {
		t.Fatalf("media relay operations not discovered: %v", ids)
	}
	if isResponsiveQueryIDOperation("UserPhotoTimeline") || isResponsiveQueryIDOperation("UserVideoTimeline") {
		t.Fatal("media relay operations must only be discovered from Relay definitions")
	}
}

func TestDiscoverQueryIDsFromXWebProfileChunks(t *testing.T) {
	h := newHarness(t, func(h *testHarness, w http.ResponseWriter, r *http.Request) {
		switch r.URL.Path {
		case "/":
			w.Header().Set("Content-Type", "text/html")
			_, _ = w.Write([]byte(`<html><link rel="modulepreload" href="/x-web/entry-client.js"></html>`))
		case "/x":
			w.Header().Set("Content-Type", "text/html")
			_, _ = w.Write([]byte(`<html><script>const assets=["http://` + r.Host + `/x-web/assets/profile.js"];</script></html>`))
		case "/x-web/entry-client.js":
			_, _ = w.Write([]byte(`import{a as e}from"./assets/startup.js";`))
		case "/x-web/assets/startup.js":
			_, _ = w.Write([]byte("params:{id:`gFItwaarqCVk6mXBeVywRA`,metadata:{},name:`UserByScreenName`,operationKind:`query`}"))
		case "/x-web/assets/profile.js":
			_, _ = w.Write([]byte("params:{id:`JPHh5YxR8-2_Y5zRE0FHrQ`,metadata:{},name:`UserOriginalsTimeline`,operationKind:`query`}"))
		default:
			w.WriteHeader(http.StatusNotFound)
		}
	})
	ids, err := discoverQueryIDs(context.Background(), h.engine, "")
	if err != nil {
		t.Fatalf("discoverQueryIDs: %v", err)
	}
	if ids["UserOriginalsTimeline"] != "JPHh5YxR8-2_Y5zRE0FHrQ" {
		t.Fatalf("ids = %v, want UserOriginalsTimeline from profile route chunk", ids)
	}
	if _, ok := ids["UserByScreenName"]; ok {
		t.Fatalf("new x-web UserByScreenName must not overwrite responsive queryId: %v", ids)
	}
	table := &queryIDTable{ids: ids}
	got := table.rewrite(xapi.UserTweetsPath())
	want := xapi.GraphQLPath("JPHh5YxR8-2_Y5zRE0FHrQ", "UserOriginalsTimeline")
	if got != want {
		t.Fatalf("rewrite = %q, want %q", got, want)
	}
}
