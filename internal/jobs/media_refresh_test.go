package jobs

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"net/http"
	"net/http/httptest"
	"net/url"
	"strings"
	"sync/atomic"
	"testing"
	"time"

	"github.com/chenbin3625/open-Xdownload/internal/config"
	"github.com/chenbin3625/open-Xdownload/internal/downloader"
	"github.com/chenbin3625/open-Xdownload/internal/parser"
	"github.com/chenbin3625/open-Xdownload/internal/storage"
	"github.com/chenbin3625/open-Xdownload/internal/xapi"
	"github.com/chenbin3625/open-Xdownload/internal/xclient"
)

func TestDownloadMediaRefreshesForbiddenURL(t *testing.T) {
	const tweetID = "101"
	const oldURL = "https://pbs.twimg.com/media/old.jpg"
	const newURL = "https://pbs.twimg.com/media/new.jpg?name=orig&sig=token%2Bplus"
	const sameKeyURL = oldURL + "?name=orig"
	for _, tc := range []struct {
		name         string
		assets       bool
		associatedID string
		freshID      string
		freshURL     string
		denial       string
		retryDenial  string
		wantAPI      int32
		wantRetry    int32
	}{
		{name: "direct download with tweet ID", associatedID: tweetID, freshID: "200", freshURL: sameKeyURL, wantAPI: 1, wantRetry: 1},
		{name: "asset download matches stable media ID", assets: true, associatedID: tweetID, freshID: "200", freshURL: newURL, wantAPI: 1, wantRetry: 1},
		{name: "tweet inaccessible", associatedID: tweetID, denial: "expired", wantAPI: 1},
		{name: "different media", associatedID: tweetID, freshID: "201", freshURL: newURL, denial: "expired", wantAPI: 1},
		{name: "same URL", associatedID: tweetID, freshID: "200", freshURL: oldURL, denial: "expired", wantAPI: 1},
		{name: "same URL after photo sizing", associatedID: tweetID, freshID: "200", freshURL: oldURL + "?name=4096x4096", denial: "expired", wantAPI: 1},
		{name: "untrusted host", associatedID: tweetID, freshID: "200", freshURL: "https://outside.example/media/new.jpg", denial: "expired", wantAPI: 1},
		{name: "HTTP downgrade", associatedID: tweetID, freshID: "200", freshURL: "http://pbs.twimg.com/media/new.jpg", denial: "expired", wantAPI: 1},
		{name: "refreshed URL also forbidden", associatedID: tweetID, freshID: "200", freshURL: newURL, denial: "expired", retryDenial: "still forbidden", wantAPI: 1, wantRetry: 1},
		{name: "without tweet ID", denial: "expired"},
		{name: "DMCA stays permanent", associatedID: tweetID, denial: "DMCA"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			ctx := t.Context()
			manager, store, cfg := newDedupTestManager(t, t.TempDir())
			if !tc.assets {
				useLegacyStorage(t, store)
			}
			var initialCalls, apiCalls, retryCalls atomic.Int32
			cfg = archiveMediaRefreshClient(t, store, cfg, func(w http.ResponseWriter, r *http.Request) {
				for _, name := range []string{"Cookie", "Authorization", "X-Csrf-Token", "X-Twitter-Auth-Type", "X-Twitter-Active-User"} {
					if r.Header.Get(name) != "" {
						t.Errorf("CDN received %s", name)
					}
				}
				requestURL := "https://" + r.Host + r.URL.RequestURI()
				if requestURL == oldURL+"?name=4096x4096" {
					initialCalls.Add(1)
					message := tc.denial
					if message == "" {
						message = "expired"
					}
					http.Error(w, message, http.StatusForbidden)
					return
				}
				retryCalls.Add(1)
				if requestURL != tc.freshURL || apiCalls.Load() != 1 {
					t.Errorf("unexpected CDN retry URL %q after %d API requests", requestURL, apiCalls.Load())
				}
				if tc.retryDenial != "" {
					http.Error(w, tc.retryDenial, http.StatusForbidden)
					return
				}
				w.Header().Set("Content-Type", "image/jpeg")
				_, _ = w.Write([]byte("image bytes"))
			})
			manager.SetProxyPool(&fakeProxyPool{mediaURL: cfg.ProxyURL})
			api := httptest.NewTLSServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
				apiCalls.Add(1)
				var variables map[string]any
				if err := json.Unmarshal([]byte(r.URL.Query().Get("variables")), &variables); err != nil || variables["restId"] != tweetID ||
					r.Method != http.MethodGet || !strings.HasSuffix(r.URL.Path, "/TweetResultByRestId") || initialCalls.Load() != 1 {
					t.Errorf("unexpected refresh request %s %s with variables %v", r.Method, r.URL.Path, variables)
				}
				if auth, err := r.Cookie("auth_token"); err != nil || auth.Value != "test-auth" || r.Header.Get("X-Csrf-Token") != "test-csrf" {
					t.Error("tweet API did not receive account authentication")
				}
				w.Header().Set("Content-Type", "application/json")
				if tc.freshURL == "" {
					_, _ = fmt.Fprint(w, `{"data":{"tweet_result_by_rest_id":{}}}`)
					return
				}
				_, _ = fmt.Fprintf(w, `{"data":{"tweet_result_by_rest_id":{"result":{"__typename":"Tweet","rest_id":%q,"legacy":{"full_text":"tweet","extended_entities":{"media":[{"id_str":%q,"type":"photo","media_url_https":%q}]}}}}}}`, tweetID, tc.freshID, tc.freshURL)
			}))
			defer api.Close()
			manager.SetXSourceFactory(func(ctx context.Context, cfg config.AppConfig) (xapi.Source, error) {
				return xclient.NewSourceFromAccounts(cfg, []xclient.Account{{AuthToken: "test-auth", CSRFToken: "test-csrf", Primary: true}},
					xclient.Options{BaseURL: api.URL, Transport: api.Client().Transport, DisablePacing: true})
			})
			job, err := store.CreateJob(ctx, storage.JobKindMediaURL, oldURL, "media")
			if err != nil {
				t.Fatal(err)
			}
			var options mediaDownloadOptions
			if tc.associatedID != "" && tc.freshURL != sameKeyURL {
				options.tweet = &parser.TweetData{ID: tweetID, Media: []parser.Media{{ID: "200", Type: parser.MediaPhoto, URL: oldURL}}}
			}
			_, err = manager.downloadMediaWithContext(ctx, ctx, job, cfg, options, oldURL, tc.associatedID, "", "photo", true, time.Time{})
			if tc.denial == "" {
				if err != nil {
					t.Fatal(err)
				}
				record, err := store.GetDownloadByTweetMedia(ctx, tweetID, oldURL)
				if err != nil || record == nil || record.Bytes != int64(len("image bytes")) {
					t.Fatalf("original URL download record = %+v, error = %v", record, err)
				}
				if result, err := manager.downloadMediaWithContext(ctx, ctx, job, cfg, options, oldURL, tc.associatedID, "", "photo", true, time.Time{}); err != nil || !result.skipped {
					t.Fatalf("repeat download result = %+v, error = %v", result, err)
				}
			} else {
				var statusErr *downloader.HTTPStatusError
				wantDenial := tc.denial
				if tc.retryDenial != "" {
					wantDenial = tc.retryDenial
				}
				if !errors.As(err, &statusErr) || statusErr.StatusCode != http.StatusForbidden || statusErr.Payload != wantDenial {
					t.Fatalf("download error = %v, want HTTP 403 %q", err, wantDenial)
				}
				if isPermanentlyUnavailableMediaError(err) != (tc.denial == "DMCA") {
					t.Fatalf("unexpected permanent classification for %v", err)
				}
			}
			if first, refresh, retry := initialCalls.Load(), apiCalls.Load(), retryCalls.Load(); first != 1 || refresh != tc.wantAPI || retry != tc.wantRetry {
				t.Fatalf("initial CDN/API/retry requests = %d/%d/%d, want 1/%d/%d", first, refresh, retry, tc.wantAPI, tc.wantRetry)
			}
		})
	}
}

func TestDownloadMediaRefreshRejectsDowngradeAfterHTTPSRedirect(t *testing.T) {
	const mediaURL = "http://pbs.twimg.com/media/image.jpg"
	const tweetID = "101"
	ctx := t.Context()
	manager, _, cfg := newDedupTestManager(t, t.TempDir())
	manager.SetXSourceFactory(func(context.Context, config.AppConfig) (xapi.Source, error) {
		return &retryRefreshSource{&stubXSource{fetchTweet: func(context.Context, string, parser.ParseOptions) (parser.TweetData, error) {
			return parser.TweetData{ID: tweetID, Media: []parser.Media{{Type: parser.MediaPhoto, URL: mediaURL + "?name=orig"}}}, nil
		}}}, nil
	})
	failedURL, err := url.Parse("https://pbs.twimg.com/media/image.jpg")
	if err != nil {
		t.Fatal(err)
	}
	forbidden := &downloader.HTTPStatusError{StatusCode: http.StatusForbidden, RequestURL: failedURL}
	_, err = manager.downloadMediaFromCDN(ctx, cfg, mediaURL, tweetID, nil, downloader.Options{}, func(requestURL string, _ downloader.Options) (downloader.Result, error) {
		if requestURL != mediaURL {
			t.Fatalf("unexpected retry to %q after an HTTPS response", requestURL)
		}
		return downloader.Result{}, forbidden
	})
	if !errors.Is(err, forbidden) {
		t.Fatalf("download error = %v, want original HTTP 403", err)
	}
}
