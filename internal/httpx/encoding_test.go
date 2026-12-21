package httpx

import "testing"

func TestNegotiateEncoding(t *testing.T) {
	cases := []struct {
		header    string
		supported []string
		want      string
	}{
		{"gzip, deflate, br", []string{"br", "gzip"}, "br"},
		{"gzip, deflate, br", []string{"zstd", "gzip"}, "gzip"},
		{"gzip", []string{"br", "gzip"}, "gzip"},
		{"", []string{"br", "gzip"}, ""},
		{"br;q=0, gzip", []string{"br", "gzip"}, "gzip"},
		{"gzip;q=0, br;q=0", []string{"br", "gzip"}, ""},
		{"gzip;q=0.5, br;q=0.9", []string{"br", "gzip"}, "br"},
		{"GZip, BR", []string{"br", "gzip"}, "br"},
		{"deflate", []string{"br", "gzip"}, ""},
		{"*", []string{"br", "gzip"}, "br"},
		{"br;q=0, *", []string{"br", "gzip"}, "gzip"},
		{"*;q=0", []string{"br", "gzip"}, ""},
	}
	for _, tc := range cases {
		got := NegotiateEncoding(tc.header, tc.supported...)
		if got != tc.want {
			t.Errorf("NegotiateEncoding(%q, %v) = %q, want %q", tc.header, tc.supported, got, tc.want)
		}
	}
}

func TestNegotiateEncodingIgnoresMalformedParams(t *testing.T) {
	// Invalid or out-of-range q values must evaluate to q=0 (not accepted).
	if got := NegotiateEncoding("br;q=, gzip", "br", "gzip"); got != "gzip" {
		t.Fatalf("malformed q should be rejected (q=0), got %q", got)
	}
	if got := NegotiateEncoding("gzip; q=2", "br", "gzip"); got != "" {
		t.Fatalf("out-of-range q should be rejected (q=0), got %q", got)
	}
	if got := NegotiateEncoding("gzip; q=-0.5", "br", "gzip"); got != "" {
		t.Fatalf("negative q should be rejected (q=0), got %q", got)
	}
	if got := NegotiateEncoding("gzip; q=Inf", "br", "gzip"); got != "" {
		t.Fatalf("Inf q should be rejected (q=0), got %q", got)
	}
}

func TestNegotiateEncodingFindsQualityParameterAfterOtherParameters(t *testing.T) {
	if got := NegotiateEncoding("gzip;level=1;q=0, br", "gzip", "br"); got != "br" {
		t.Fatalf("quality parameter after another parameter was ignored: got %q, want br", got)
	}
	if got := NegotiateEncoding("GZip;foo=bar;Q=0, br", "gzip", "br"); got != "br" {
		t.Fatalf("case-insensitive quality parameter was ignored: got %q, want br", got)
	}
}

func TestNegotiateEncodingCaseInsensitiveSupportedAndNaNQuality(t *testing.T) {
	if got := NegotiateEncoding("br, gzip", "BR", "GZIP"); got != "BR" {
		t.Fatalf("got %q, want BR", got)
	}
	if got := NegotiateEncoding("br;q=NaN, gzip", "br", "gzip"); got != "gzip" {
		t.Fatalf("q=NaN should be rejected (q=0), got %q", got)
	}
}
