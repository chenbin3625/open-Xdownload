package storage

import "testing"

func TestChooseDedupKeeperStrategies(t *testing.T) {
	files := []DedupFile{
		{Path: "/b/file.png", ModNS: 200},
		{Path: "/a/file.png", ModNS: 100, DownloadRefs: 3, AssetRefs: 1},
		{Path: "/very/long/path.png", ModNS: 300, DownloadRefs: 1},
	}
	cases := []struct {
		strategy string
		manual   string
		want     string
	}{
		{strategy: "referenced", want: "/a/file.png"},
		{strategy: "", want: "/a/file.png"},
		{strategy: "oldest", want: "/a/file.png"},
		{strategy: "newest", want: "/very/long/path.png"},
		{strategy: "shortest", want: "/a/file.png"},
		{strategy: "manual", manual: "/very/long/path.png", want: "/very/long/path.png"},
		{strategy: "manual", manual: "/missing.png", want: "/a/file.png"},
	}
	for _, tc := range cases {
		if got := ChooseDedupKeeper(files, tc.strategy, tc.manual); got != tc.want {
			t.Fatalf("strategy %q manual %q = %q, want %q", tc.strategy, tc.manual, got, tc.want)
		}
	}
}
