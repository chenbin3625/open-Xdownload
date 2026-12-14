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
	if _, err := os.Stat(corruptPNG + ".xmp.tmp"); !os.IsNotExist(err) {
		t.Fatal("stale .xmp.tmp left behind for corrupt PNG")
	}
}
