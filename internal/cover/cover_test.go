package cover

import (
	"bytes"
	"encoding/base64"
	"image"
	"image/png"
	"os"
	"path/filepath"
	"strings"
	"testing"
)

func TestGenerate(t *testing.T) {
	b := Generate()
	if len(b) < 200 {
		t.Fatalf("tiny png %d", len(b))
	}
	if !bytes.HasPrefix(b, []byte{137, 80, 78, 71, 13, 10, 26, 10}) {
		t.Fatal("missing png magic")
	}
}

func TestLoadFile(t *testing.T) {
	p := filepath.Join(t.TempDir(), "c.png")
	src := Generate()
	if err := os.WriteFile(p, src, 0o644); err != nil {
		t.Fatal(err)
	}
	got, err := Load(p)
	if err != nil {
		t.Fatal(err)
	}
	if !bytes.Equal(got, src) {
		t.Fatal("mismatch")
	}
}

func TestInlineDataURIBoundariesAndValidation(t *testing.T) {
	if !IsInlineDataURI("  DATA:image/png;base64,abc") {
		t.Fatal("expected case-insensitive data: detection")
	}
	if IsInlineDataURI("https://example.com/a.png") {
		t.Fatal("expected https URL not to be detected as data URI")
	}

	// Valid PNG with embedded whitespace decodes cleanly.
	img := image.NewRGBA(image.Rect(0, 0, 2, 2))
	var buf bytes.Buffer
	if err := png.Encode(&buf, img); err != nil {
		t.Fatal(err)
	}
	enc := base64.StdEncoding.EncodeToString(buf.Bytes())
	padded := "data:image/png;base64," + enc[:8] + "\n  " + enc[8:]
	decoded, ct, err := DecodeInlineDataURI(padded)
	if err != nil {
		t.Fatalf("DecodeInlineDataURI valid PNG: %v", err)
	}
	if ct != "image/png" || !bytes.Equal(decoded, buf.Bytes()) {
		t.Fatalf("decoded mismatch: ct=%q len=%d", ct, len(decoded))
	}

	// Pin the documented 5 MiB literal cap so raising MaxInlineImageBytes fails the test.
	const wantMaxBytes = 5 << 20
	if MaxInlineImageBytes != wantMaxBytes {
		t.Fatalf("MaxInlineImageBytes=%d, want %d", MaxInlineImageBytes, wantMaxBytes)
	}

	// Oversized payload > 5 MiB is rejected before decoding full image.
	oversizedRaw := make([]byte, wantMaxBytes+1)
	oversizedURI := "data:image/png;base64," + base64.StdEncoding.EncodeToString(oversizedRaw)
	if _, _, err := DecodeInlineDataURI(oversizedURI); err == nil || !strings.Contains(err.Error(), "exceeds maximum size") {
		t.Fatalf("expected maximum size error for > 5 MiB, got %v", err)
	}

	// Exact 5 MiB passes size guard (then fails magic check as zeros).
	boundaryRaw := make([]byte, wantMaxBytes)
	boundaryURI := "data:image/png;base64," + base64.StdEncoding.EncodeToString(boundaryRaw)
	if _, _, err := DecodeInlineDataURI(boundaryURI); err == nil || strings.Contains(err.Error(), "exceeds maximum size") {
		t.Fatalf("expected non-size error at exact 5 MiB boundary, got %v", err)
	}
}
