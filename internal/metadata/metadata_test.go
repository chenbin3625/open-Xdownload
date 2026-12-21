package metadata

import (
	"bytes"
	"encoding/json"
	"image"
	"image/color"
	"image/jpeg"
	"image/png"
	"os"
	"path/filepath"
	"testing"
	"time"

	"github.com/chenbin3625/open-Xdownload/internal/parser"
)

func TestWriteSidecarAndEmbedJPEGAndPNG(t *testing.T) {
	dir := t.TempDir()
	img := image.NewRGBA(image.Rect(0, 0, 8, 8))
	img.Set(2, 2, color.RGBA{R: 255, G: 128, B: 64, A: 255})

	tweet := parser.TweetData{
		ID:        "12345",
		URL:       "https://x.com/alice/status/12345",
		Text:      "Hello <world> & X",
		CreatedAt: time.Date(2026, 11, 20, 10, 0, 0, 0, time.UTC),
		Author:    parser.Author{ID: "42", Name: "Alice", ScreenName: "alice"},
	}
	media := parser.Media{ID: "m1", Type: parser.MediaPhoto, URL: "https://pbs.twimg.com/media/abc.jpg", AltText: "A sunset"}

	jpgPath := filepath.Join(dir, "sample.jpg")
	f, err := os.Create(jpgPath)
	if err != nil {
		t.Fatal(err)
	}
	if err := jpeg.Encode(f, img, nil); err != nil {
		t.Fatal(err)
	}
	_ = f.Close()

	if err := WriteSidecarAndEmbed(jpgPath, tweet, media); err != nil {
		t.Fatalf("JPEG WriteSidecarAndEmbed: %v", err)
	}
	rawJPG, err := os.ReadFile(jpgPath)
	if err != nil {
		t.Fatal(err)
	}
	if !bytes.Contains(rawJPG, []byte("http://ns.adobe.com/xap/1.0/")) || !bytes.Contains(rawJPG, []byte("x-tweet:12345")) {
		t.Fatal("JPEG missing embedded XMP")
	}
	if _, err := jpeg.Decode(bytes.NewReader(rawJPG)); err != nil {
		t.Fatalf("embedded JPEG no longer decodable: %v", err)
	}
	sidecarBytes, err := os.ReadFile(jpgPath + ".json")
	if err != nil {
		t.Fatalf("missing JSON sidecar: %v", err)
	}
	var sc Sidecar
	if err := json.Unmarshal(sidecarBytes, &sc); err != nil || sc.TweetID != "12345" || sc.AltText != "A sunset" {
		t.Fatalf("unexpected sidecar: %+v err=%v", sc, err)
	}

	pngPath := filepath.Join(dir, "sample.png")
	pf, err := os.Create(pngPath)
	if err != nil {
		t.Fatal(err)
	}
	if err := png.Encode(pf, img); err != nil {
		t.Fatal(err)
	}
	_ = pf.Close()
	if err := WriteSidecarAndEmbed(pngPath, tweet, media); err != nil {
		t.Fatalf("PNG WriteSidecarAndEmbed: %v", err)
	}
	rawPNG, err := os.ReadFile(pngPath)
	if err != nil {
		t.Fatal(err)
	}
	if !bytes.Contains(rawPNG, []byte("XML:com.adobe.xmp")) {
		t.Fatal("PNG missing embedded XMP chunk")
	}
	if _, err := png.Decode(bytes.NewReader(rawPNG)); err != nil {
		t.Fatalf("embedded PNG no longer decodable: %v", err)
	}
}

func TestStreamingXMPReplaceAndCorruptSafety(t *testing.T) {
	dir := t.TempDir()
	// Create a larger image (>128KB PNG/JPEG) to exercise multi-buffer streaming.
	img := image.NewRGBA(image.Rect(0, 0, 256, 256))
	for y := 0; y < 256; y++ {
		for x := 0; x < 256; x++ {
			img.Set(x, y, color.RGBA{R: uint8((x*7 + y*13) % 256), G: uint8((x*3 + y*17) % 256), B: uint8((x + y*5) % 256), A: 255})
		}
	}

	t1 := parser.TweetData{
		ID: "111", URL: "https://x.com/a/status/111", Text: "First version",
		CreatedAt: time.Date(2026, 11, 20, 10, 0, 0, 0, time.UTC),
		Author:    parser.Author{ID: "1", Name: "Alice", ScreenName: "alice"},
	}
	t2 := parser.TweetData{
		ID: "222", URL: "https://x.com/a/status/222", Text: "Second version",
		CreatedAt: time.Date(2026, 11, 21, 12, 0, 0, 0, time.UTC),
		Author:    parser.Author{ID: "1", Name: "Alice", ScreenName: "alice"},
	}
	media := parser.Media{ID: "m1", Type: parser.MediaPhoto, URL: "https://pbs.twimg.com/media/abc.jpg"}

	jpgPath := filepath.Join(dir, "large.jpg")
	f, err := os.Create(jpgPath)
	if err != nil {
		t.Fatal(err)
	}
	if err := jpeg.Encode(f, img, &jpeg.Options{Quality: 95}); err != nil {
		t.Fatal(err)
	}
	_ = f.Close()

	if err := WriteSidecarAndEmbed(jpgPath, t1, media); err != nil {
		t.Fatal(err)
	}
	if err := WriteSidecarAndEmbed(jpgPath, t2, media); err != nil {
		t.Fatal(err)
	}
	rawJPG, err := os.ReadFile(jpgPath)
	if err != nil {
		t.Fatal(err)
	}
	if bytes.Count(rawJPG, []byte(jpegXMPHeader)) != 1 {
		t.Fatalf("expected exactly 1 JPEG XMP segment after re-embed, got %d", bytes.Count(rawJPG, []byte(jpegXMPHeader)))
	}
	if !bytes.Contains(rawJPG, []byte("x-tweet:222")) || bytes.Contains(rawJPG, []byte("x-tweet:111")) {
		t.Fatal("JPEG XMP replacement did not update payload")
	}
	if _, err := jpeg.Decode(bytes.NewReader(rawJPG)); err != nil {
		t.Fatalf("re-embedded JPEG decode failed: %v", err)
	}

	pngPath := filepath.Join(dir, "large.png")
	pf, err := os.Create(pngPath)
	if err != nil {
		t.Fatal(err)
	}
	if err := png.Encode(pf, img); err != nil {
		t.Fatal(err)
	}
	_ = pf.Close()
	if err := WriteSidecarAndEmbed(pngPath, t1, media); err != nil {
		t.Fatal(err)
	}
	if err := WriteSidecarAndEmbed(pngPath, t2, media); err != nil {
		t.Fatal(err)
	}
	rawPNG, err := os.ReadFile(pngPath)
	if err != nil {
		t.Fatal(err)
	}
	if bytes.Count(rawPNG, []byte(pngXMPKeyword)) != 1 {
		t.Fatalf("expected exactly 1 PNG XMP chunk after re-embed, got %d", bytes.Count(rawPNG, []byte(pngXMPKeyword)))
	}
	if !bytes.Contains(rawPNG, []byte("x-tweet:222")) || bytes.Contains(rawPNG, []byte("x-tweet:111")) {
		t.Fatal("PNG XMP replacement did not update payload")
	}
	if _, err := png.Decode(bytes.NewReader(rawPNG)); err != nil {
		t.Fatalf("re-embedded PNG decode failed: %v", err)
	}

	// Corrupt/truncated PNG should be skipped without leaving temp files or altering original.
	corruptPNG := filepath.Join(dir, "corrupt.png")
	corruptBytes := append(append([]byte{}, pngSignature...), 0, 0, 1, 0, 'I', 'H', 'D', 'R', 1, 2, 3)
	if err := os.WriteFile(corruptPNG, corruptBytes, 0o600); err != nil {
		t.Fatal(err)
	}
	if err := WriteSidecarAndEmbed(corruptPNG, t1, media); err != nil {
		t.Fatalf("corrupt PNG returned error: %v", err)
	}
	after, _ := os.ReadFile(corruptPNG)
	if !bytes.Equal(after, corruptBytes) {
		t.Fatal("corrupt PNG was modified")
	}
	if leftover, err := filepath.Glob(filepath.Join(dir, ".xdl-*.part")); err != nil || len(leftover) != 0 {
		t.Fatalf("stale .xdl-*.part left behind for corrupt PNG: %v (err=%v)", leftover, err)
	}
}

func TestWriteSidecarAndEmbedWithHashAndJPEGAPP0Order(t *testing.T) {
	dir := t.TempDir()
	img := image.NewRGBA(image.Rect(0, 0, 16, 16))
	tweet := parser.TweetData{
		ID: "333", URL: "https://x.com/a/status/333", Text: "Order check <ok> & 'q'",
		CreatedAt: time.Date(2026, 11, 22, 8, 0, 0, 0, time.UTC),
		Author:    parser.Author{ID: "1", Name: "Alice", ScreenName: "alice"},
	}
	media := parser.Media{ID: "m1", Type: parser.MediaPhoto, URL: "https://pbs.twimg.com/media/order.jpg"}

	jpgPath := filepath.Join(dir, "app0.jpg")
	var buf bytes.Buffer
	if err := jpeg.Encode(&buf, img, nil); err != nil {
		t.Fatal(err)
	}
	// Prepend a standard JFIF APP0 segment after SOI (Go's jpeg.Encode starts at DQT).
	encoded := buf.Bytes()
	app0 := []byte{0xFF, 0xE0, 0x00, 0x10, 'J', 'F', 'I', 'F', 0x00, 0x01, 0x01, 0x00, 0x00, 0x01, 0x00, 0x01, 0x00, 0x00}
	orig := make([]byte, 0, len(encoded)+len(app0))
	orig = append(orig, encoded[:2]...)
	orig = append(orig, app0...)
	orig = append(orig, encoded[2:]...)
	if err := os.WriteFile(jpgPath, orig, 0o600); err != nil {
		t.Fatal(err)
	}
	hashHex, size, modified, err := WriteSidecarAndEmbedWithHash(jpgPath, tweet, media)
	if err != nil {
		t.Fatalf("WriteSidecarAndEmbedWithHash: %v", err)
	}
	if !modified || hashHex == "" || size <= 0 {
		t.Fatalf("unexpected result: hash=%q size=%d modified=%v", hashHex, size, modified)
	}
	after, err := os.ReadFile(jpgPath)
	if err != nil {
		t.Fatal(err)
	}
	if int64(len(after)) != size {
		t.Fatalf("size mismatch: got %d, file has %d", size, len(after))
	}
	if after[0] != 0xFF || after[1] != 0xD8 || after[2] != 0xFF || after[3] != 0xE0 {
		t.Fatalf("leading APP0 (JFIF) was not preserved before XMP: %x", after[:min(8, len(after))])
	}
	if _, err := jpeg.Decode(bytes.NewReader(after)); err != nil {
		t.Fatalf("decoded failed: %v", err)
	}
	entries, err := os.ReadDir(dir)
	if err != nil {
		t.Fatal(err)
	}
	for _, entry := range entries {
		if filepath.Ext(entry.Name()) == ".part" {
			t.Fatalf("leftover temp file: %s", entry.Name())
		}
	}

	// Re-embed with 0xFF fill bytes before existing XMP APP1; fill bytes must be dropped.
	app0Len := int(after[4])<<8 | int(after[5])
	split := 4 + app0Len
	var padded bytes.Buffer
	padded.Write(after[:split])
	padded.Write([]byte{0xFF, 0xFF})
	padded.Write(after[split:])
	if err := os.WriteFile(jpgPath, padded.Bytes(), 0o600); err != nil {
		t.Fatal(err)
	}
	_, _, modified, err = WriteSidecarAndEmbedWithHash(jpgPath, tweet, media)
	if err != nil || !modified {
		t.Fatalf("re-embed padded JPEG: modified=%v err=%v", modified, err)
	}
	afterPadded, _ := os.ReadFile(jpgPath)
	// Byte immediately after APP0 must be 0xFF 0xE1 (no leftover 0xFF fill bytes).
	if afterPadded[split] != 0xFF || afterPadded[split+1] != 0xE1 {
		t.Fatalf("expected XMP APP1 immediately after APP0 without dangling FF fill, got %x", afterPadded[split:split+4])
	}

	// Corrupt PNG returns modified=false with no error.
	corruptPNG := filepath.Join(dir, "bad.png")
	if err := os.WriteFile(corruptPNG, []byte("not-a-png"), 0o600); err != nil {
		t.Fatal(err)
	}
	_, _, modified, err = WriteSidecarAndEmbedWithHash(corruptPNG, tweet, media)
	if err != nil || modified {
		t.Fatalf("corrupt PNG got modified=%v err=%v, want (false, nil)", modified, err)
	}
}

func TestEmbedNeverOverwritesTruncatedOrMalformedJPEGAndPNG(t *testing.T) {
	dir := t.TempDir()
	tweet := parser.TweetData{
		ID: "444", URL: "https://x.com/a/status/444", Text: "Safety check",
		CreatedAt: time.Date(2026, 11, 22, 8, 0, 0, 0, time.UTC),
		Author:    parser.Author{ID: "1", Name: "Alice", ScreenName: "alice"},
	}
	media := parser.Media{ID: "m1", Type: parser.MediaPhoto, URL: "https://pbs.twimg.com/media/malformed.jpg"}

	// 1. Truncated JPEG APP0 (claims length 16, only 4 payload bytes present).
	// 2. JPEG with invalid segment length < 2.
	// 3. JPEG with non-0xFF garbage before SOS.
	// 4. JPEG with truncated DQT segment (no SOS/EOI).
	jpgCases := []struct {
		name string
		data []byte
	}{
		{"truncated-app0", []byte{0xFF, 0xD8, 0xFF, 0xE0, 0x00, 0x10, 'J', 'F', 'I', 'F'}},
		{"bad-length-lt-2", []byte{0xFF, 0xD8, 0xFF, 0xFE, 0x00, 0x01, 0xAA, 0xBB}},
		{"garbage-before-sos", []byte{0xFF, 0xD8, 0x12, 0x34, 0x56, 0x78}},
		{"truncated-dqt", []byte{0xFF, 0xD8, 0xFF, 0xDB, 0x00, 0x43, 0x00, 0x01, 0x02}},
	}
	for _, tc := range jpgCases {
		t.Run("jpeg-"+tc.name, func(t *testing.T) {
			p := filepath.Join(dir, tc.name+".jpg")
			if err := os.WriteFile(p, tc.data, 0o600); err != nil {
				t.Fatal(err)
			}
			hashHex, size, modified, err := WriteSidecarAndEmbedWithHash(p, tweet, media)
			if err != nil || modified || hashHex != "" || size != 0 {
				t.Fatalf("got (%q, %d, %v, %v), want (\"\", 0, false, nil)", hashHex, size, modified, err)
			}
			after, err := os.ReadFile(p)
			if err != nil {
				t.Fatal(err)
			}
			if !bytes.Equal(after, tc.data) {
				t.Fatalf("malformed JPEG %s was overwritten/truncated: got %x want %x", tc.name, after, tc.data)
			}
			if leftover, _ := filepath.Glob(filepath.Join(dir, ".xdl-*.part")); len(leftover) != 0 {
				t.Fatalf("leftover temp files: %v", leftover)
			}
		})
	}

	// Build a valid PNG to slice for PNG truncation/malformed cases.
	img := image.NewRGBA(image.Rect(0, 0, 8, 8))
	var validPNG bytes.Buffer
	if err := png.Encode(&validPNG, img); err != nil {
		t.Fatal(err)
	}
	validPNGBytes := validPNG.Bytes()
	// Signature (8) + IHDR chunk (4 len + 4 type + 13 data + 4 crc = 25) = 33 bytes.
	ihdrOnly := append([]byte{}, validPNGBytes[:33]...)
	ihdrWithTrailingTrunc := append(append([]byte{}, ihdrOnly...), 0x00, 0x00, 0x00, 0x05, 'I')
	nonIHDRFirst := append(append([]byte{}, pngSignature...), buildPNGChunk("tEXt", []byte("k\x00v"))...)
	nonIHDRFirst = append(nonIHDRFirst, validPNGBytes[8:]...)
	trailingAfterIEND := append(append([]byte{}, validPNGBytes...), 0xDE, 0xAD, 0xBE)

	pngCases := []struct {
		name string
		data []byte
	}{
		{"ihdr-no-iend", ihdrOnly},
		{"ihdr-truncated-trailing", ihdrWithTrailingTrunc},
		{"non-ihdr-first", nonIHDRFirst},
		{"trailing-after-iend", trailingAfterIEND},
	}
	for _, tc := range pngCases {
		t.Run("png-"+tc.name, func(t *testing.T) {
			p := filepath.Join(dir, tc.name+".png")
			if err := os.WriteFile(p, tc.data, 0o600); err != nil {
				t.Fatal(err)
			}
			hashHex, size, modified, err := WriteSidecarAndEmbedWithHash(p, tweet, media)
			if err != nil || modified || hashHex != "" || size != 0 {
				t.Fatalf("got (%q, %d, %v, %v), want (\"\", 0, false, nil)", hashHex, size, modified, err)
			}
			after, err := os.ReadFile(p)
			if err != nil {
				t.Fatal(err)
			}
			if !bytes.Equal(after, tc.data) {
				t.Fatalf("malformed PNG %s was overwritten/truncated", tc.name)
			}
			if leftover, _ := filepath.Glob(filepath.Join(dir, ".xdl-*.part")); len(leftover) != 0 {
				t.Fatalf("leftover temp files: %v", leftover)
			}
		})
	}
}

func TestEmbedJPEGXMPPreservesExifBeforeXMP(t *testing.T) {
	dir := t.TempDir()
	img := image.NewRGBA(image.Rect(0, 0, 12, 12))
	var baseBuf bytes.Buffer
	if err := jpeg.Encode(&baseBuf, img, nil); err != nil {
		t.Fatal(err)
	}
	encoded := baseBuf.Bytes()

	makeAPP1 := func(payload []byte) []byte {
		segLen := len(payload) + 2
		seg := make([]byte, 4+len(payload))
		seg[0], seg[1] = 0xFF, 0xE1
		seg[2], seg[3] = byte(segLen>>8), byte(segLen)
		copy(seg[4:], payload)
		return seg
	}

	app0 := []byte{0xFF, 0xE0, 0x00, 0x10, 'J', 'F', 'I', 'F', 0x00, 0x01, 0x01, 0x00, 0x00, 0x01, 0x00, 0x01, 0x00, 0x00}
	// Test both a short Exif payload (< len(jpegXMPHeader)) and a longer Exif payload.
	shortExif := makeAPP1([]byte("Exif\x00\x00II*\x00\x08\x00\x00\x00"))
	longExif := makeAPP1(append([]byte("Exif\x00\x00II*\x00\x08\x00\x00\x00"), bytes.Repeat([]byte{0x00}, 40)...))

	tweet1 := parser.TweetData{
		ID: "555", URL: "https://x.com/a/status/555", Text: "Exif order first",
		CreatedAt: time.Date(2026, 11, 22, 8, 0, 0, 0, time.UTC),
		Author:    parser.Author{ID: "1", Name: "Alice", ScreenName: "alice"},
	}
	tweet2 := parser.TweetData{
		ID: "666", URL: "https://x.com/a/status/666", Text: "Exif order re-embed",
		CreatedAt: time.Date(2026, 11, 23, 8, 0, 0, 0, time.UTC),
		Author:    parser.Author{ID: "1", Name: "Alice", ScreenName: "alice"},
	}
	media := parser.Media{ID: "m1", Type: parser.MediaPhoto, URL: "https://pbs.twimg.com/media/exif.jpg"}

	for _, tc := range []struct {
		name    string
		prefix  []byte
		hasAPP0 bool
	}{
		{"exif-only-short", shortExif, false},
		{"exif-only-long", longExif, false},
		{"app0-then-exif", append(append([]byte{}, app0...), longExif...), true},
	} {
		t.Run(tc.name, func(t *testing.T) {
			jpgPath := filepath.Join(dir, tc.name+".jpg")
			orig := make([]byte, 0, len(encoded)+len(tc.prefix))
			orig = append(orig, encoded[:2]...)
			orig = append(orig, tc.prefix...)
			orig = append(orig, encoded[2:]...)
			if err := os.WriteFile(jpgPath, orig, 0o600); err != nil {
				t.Fatal(err)
			}
			for _, tw := range []parser.TweetData{tweet1, tweet2} {
				_, _, modified, err := WriteSidecarAndEmbedWithHash(jpgPath, tw, media)
				if err != nil || !modified {
					t.Fatalf("WriteSidecarAndEmbedWithHash(%s): modified=%v err=%v", tw.ID, modified, err)
				}
				after, err := os.ReadFile(jpgPath)
				if err != nil {
					t.Fatal(err)
				}
				exifPos := bytes.Index(after, []byte(jpegExifHeader))
				xmpPos := bytes.Index(after, []byte(jpegXMPHeader))
				if exifPos < 0 || xmpPos < 0 {
					t.Fatalf("missing Exif (%d) or XMP (%d)", exifPos, xmpPos)
				}
				if exifPos >= xmpPos {
					t.Fatalf("expected Exif (%d) before XMP (%d)", exifPos, xmpPos)
				}
				if tc.hasAPP0 {
					app0Pos := bytes.Index(after, []byte("JFIF\x00"))
					if app0Pos < 0 || app0Pos >= exifPos {
						t.Fatalf("expected APP0 (%d) before Exif (%d)", app0Pos, exifPos)
					}
				}
				if bytes.Count(after, []byte(jpegXMPHeader)) != 1 {
					t.Fatalf("expected 1 XMP segment, got %d", bytes.Count(after, []byte(jpegXMPHeader)))
				}
				if _, err := jpeg.Decode(bytes.NewReader(after)); err != nil {
					t.Fatalf("decoded JPEG failed: %v", err)
				}
			}
		})
	}
}
