package config

import (
	"testing"
	"time"
)

func TestArchiveFilterValidationAndMatching(t *testing.T) {
	raw, err := MarshalArchiveFilter(&ArchiveFilter{
		MediaTypes:      []string{"image", "VIDEO", "photo"},
		ExcludeRetweets: true,
		MinBytes:        1024,
		MinWidth:        800,
		SinceDate:       "2026-01-01",
		UntilDate:       "2026-12-31",
	})
	if err != nil {
		t.Fatalf("MarshalArchiveFilter: %v", err)
	}
	parsed, err := ParseArchiveFilterJSON(raw)
	if err != nil {
		t.Fatalf("ParseArchiveFilterJSON: %v", err)
	}
	if len(parsed.MediaTypes) != 2 || !parsed.AllowsMediaType("photo") || !parsed.AllowsMediaType("video") || parsed.AllowsMediaType("animated_gif") {
		t.Fatalf("unexpected media types: %+v", parsed.MediaTypes)
	}
	if !parsed.AllowsDimensions(1000, 500) || parsed.AllowsDimensions(640, 480) || !parsed.AllowsDimensions(0, 0) {
		t.Fatal("dimension filtering mismatch")
	}
	if !parsed.AllowsPublishedAt(time.Date(2026, 6, 1, 0, 0, 0, 0, time.UTC)) {
		t.Fatal("expected date in range")
	}
	if parsed.AllowsPublishedAt(time.Date(2025, 12, 31, 23, 59, 0, 0, time.UTC)) {
		t.Fatal("expected date before since to be rejected")
	}
	if _, err := (&ArchiveFilter{SinceDate: "2026-12-31", UntilDate: "2026-01-01"}).NormalizeAndValidate(); err == nil {
		t.Fatal("expected invalid range error")
	}
}

func TestArchiveFilterRejectsNegativeNumericFieldsEvenWhenOtherwiseEmpty(t *testing.T) {
	cases := []struct {
		name   string
		filter *ArchiveFilter
		json   string
	}{
		{"negative MinBytes alone", &ArchiveFilter{MinBytes: -1}, `{"minBytes":-1}`},
		{"negative MinWidth alone", &ArchiveFilter{MinWidth: -10}, `{"minWidth":-10}`},
		{"negative MinHeight alone", &ArchiveFilter{MinHeight: -10}, `{"minHeight":-10}`},
		{"negative MinBytes with other fields", &ArchiveFilter{ExcludeRetweets: true, MinBytes: -5}, `{"excludeRetweets":true,"minBytes":-5}`},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			if got, err := tc.filter.NormalizeAndValidate(); err == nil {
				t.Fatalf("NormalizeAndValidate() returned (%+v, nil), want error", got)
			}
			if got, err := ParseArchiveFilterJSON(tc.json); err == nil {
				t.Fatalf("ParseArchiveFilterJSON(%s) returned (%+v, nil), want error", tc.json, got)
			}
			if got, err := MarshalArchiveFilter(tc.filter); err == nil {
				t.Fatalf("MarshalArchiveFilter() returned (%q, nil), want error", got)
			}
			if _, err := ResolveSubmission(AppConfig{ArchiveFilter: tc.filter}, AppConfig{}); err == nil {
				t.Fatal("ResolveSubmission() accepted negative filter values, want error")
			}
		})
	}
}

func TestArchiveFilterMediaTypesAndDateBoundaries(t *testing.T) {
	// Invalid media type rejected.
	if _, err := (&ArchiveFilter{MediaTypes: []string{"audio"}}).NormalizeAndValidate(); err == nil {
		t.Fatal("expected invalid mediaType error")
	}
	// Whitespace-only media types normalize to nil.
	if got, err := (&ArchiveFilter{MediaTypes: []string{"", "  "}}).NormalizeAndValidate(); err != nil || got != nil {
		t.Fatalf("blank MediaTypes = (%+v, %v), want (nil, nil)", got, err)
	}
	// Alias normalization and deduplication.
	norm, err := (&ArchiveFilter{MediaTypes: []string{"gif", "ANIMATED_GIF", "image", "photo"}}).NormalizeAndValidate()
	if err != nil {
		t.Fatalf("alias normalization failed: %v", err)
	}
	if len(norm.MediaTypes) != 2 || !norm.AllowsMediaType("gif") || !norm.AllowsMediaType("image") || norm.AllowsMediaType("video") {
		t.Fatalf("unexpected normalized MediaTypes: %+v", norm.MediaTypes)
	}

	// Invalid date formats rejected.
	if _, err := (&ArchiveFilter{SinceDate: "2026/01/01"}).NormalizeAndValidate(); err == nil {
		t.Fatal("expected invalid SinceDate format error")
	}
	if _, err := (&ArchiveFilter{UntilDate: "not-a-date"}).NormalizeAndValidate(); err == nil {
		t.Fatal("expected invalid UntilDate format error")
	}

	// Exact inclusive SinceDate / UntilDate UTC boundaries (including single-day window).
	dayFilter, err := (&ArchiveFilter{SinceDate: "2026-06-15", UntilDate: "2026-06-15"}).NormalizeAndValidate()
	if err != nil {
		t.Fatalf("same-day filter failed: %v", err)
	}
	if !dayFilter.AllowsPublishedAt(time.Time{}) {
		t.Fatal("zero publishedAt should be allowed")
	}
	if dayFilter.AllowsPublishedAt(time.Date(2026, 6, 14, 23, 59, 59, 999999999, time.UTC)) {
		t.Fatal("instant before SinceDate should be rejected")
	}
	if !dayFilter.AllowsPublishedAt(time.Date(2026, 6, 15, 0, 0, 0, 0, time.UTC)) {
		t.Fatal("start of SinceDate should be allowed")
	}
	if !dayFilter.AllowsPublishedAt(time.Date(2026, 6, 15, 23, 59, 59, 999999999, time.UTC)) {
		t.Fatal("end of UntilDate should be allowed")
	}
	if dayFilter.AllowsPublishedAt(time.Date(2026, 6, 16, 0, 0, 0, 0, time.UTC)) {
		t.Fatal("start of day after UntilDate should be rejected")
	}
	// Non-UTC timezone whose UTC instant falls on the next day must be rejected.
	utcMinus4 := time.FixedZone("UTC-4", -4*3600)
	if dayFilter.AllowsPublishedAt(time.Date(2026, 6, 15, 22, 0, 0, 0, utcMinus4)) {
		t.Fatal("timestamp after UntilDate in UTC should be rejected")
	}

	// Unnormalized ArchiveFilter fallback parsing for UntilDate boundary.
	rawFilter := &ArchiveFilter{UntilDate: "2026-06-15"}
	if !rawFilter.AllowsPublishedAt(time.Date(2026, 6, 15, 23, 59, 59, 0, time.UTC)) {
		t.Fatal("raw UntilDate should allow end of day")
	}
	if rawFilter.AllowsPublishedAt(time.Date(2026, 6, 16, 0, 0, 0, 0, time.UTC)) {
		t.Fatal("raw UntilDate should reject next day 00:00:00Z")
	}
}

func TestEffectiveArchiveFilterPrecedence(t *testing.T) {
	global := &ArchiveFilter{ExcludeRetweets: true}
	jobContent := &ArchiveFilter{ExcludeReplies: true}
	jobOverlapOnly := &ArchiveFilter{SkipFollowingOverlap: true}
	jobOverlapAndContent := &ArchiveFilter{SkipFollowingOverlap: true, MinWidth: 1080}

	if got := EffectiveArchiveFilter(nil, nil); got != nil {
		t.Fatalf("EffectiveArchiveFilter(nil, nil) = %+v, want nil", got)
	}
	if got := EffectiveArchiveFilter(global, nil); got != global {
		t.Fatalf("EffectiveArchiveFilter(global, nil) = %+v, want global", got)
	}
	if got := EffectiveArchiveFilter(global, &ArchiveFilter{}); got != global {
		t.Fatalf("EffectiveArchiveFilter(global, empty) = %+v, want global", got)
	}
	if got := EffectiveArchiveFilter(global, jobOverlapOnly); got != global {
		t.Fatalf("EffectiveArchiveFilter(global, overlap-only) = %+v, want global fallback", got)
	}
	if got := EffectiveArchiveFilter(nil, jobOverlapOnly); got != nil {
		t.Fatalf("EffectiveArchiveFilter(nil, overlap-only) = %+v, want nil", got)
	}
	if got := EffectiveArchiveFilter(global, jobContent); got != jobContent {
		t.Fatalf("EffectiveArchiveFilter(global, content) = %+v, want job", got)
	}
	if got := EffectiveArchiveFilter(global, jobOverlapAndContent); got != jobOverlapAndContent {
		t.Fatalf("EffectiveArchiveFilter(global, overlap+content) = %+v, want job", got)
	}
}
