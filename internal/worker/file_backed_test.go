package worker

import (
	"bytes"
	"io"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"github.com/tvaroska/podcaster/internal/episode"
	"github.com/tvaroska/podcaster/internal/storage"
	"github.com/tvaroska/podcaster/internal/store"
	"github.com/tvaroska/podcaster/internal/tts"
)

func writeFakeExec(t *testing.T, path, script string) {
	t.Helper()
	if err := os.WriteFile(path, []byte(script), 0o755); err != nil {
		t.Fatalf("write fake binary %s: %v", path, err)
	}
}

func TestProcessWithFileBackedEngine(t *testing.T) {
	ctx := t.Context()
	dir := t.TempDir()
	beepPath := findBeep(t)
	beepBytes, err := os.ReadFile(beepPath)
	if err != nil {
		t.Fatal(err)
	}

	probeLog := filepath.Join(dir, "ffprobe.log")
	kokoroBin := filepath.Join(dir, "fake-kokoro")
	ffmpegBin := filepath.Join(dir, "ffmpeg")
	ffprobeBin := filepath.Join(dir, "ffprobe")

	writeFakeExec(t, kokoroBin, `#!/bin/sh
out=""
for arg in "$@"; do
  case "$arg" in
    --output-filename=*)
      out="${arg#--output-filename=}"
      ;;
  esac
done
printf "RIFFfakewavdata" > "$out"
`)
	writeFakeExec(t, ffmpegBin, `#!/bin/sh
for last; do true; done
cp "`+beepPath+`" "$last"
`)
	writeFakeExec(t, ffprobeBin, `#!/bin/sh
for last; do true; done
printf "%s\n" "$last" >> "`+probeLog+`"
test -f "$last" || exit 1
printf "12.34\n"
`)

	modelDir := filepath.Join(dir, "kokoro-model")
	if err := os.MkdirAll(filepath.Join(modelDir, "espeak-ng-data"), 0o755); err != nil {
		t.Fatal(err)
	}

	st, err := store.OpenSQLite(filepath.Join(dir, "filebacked.db"))
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = st.Close() })
	blob, err := storage.OpenLocal(filepath.Join(dir, "blob"))
	if err != nil {
		t.Fatal(err)
	}

	ep := &episode.Episode{
		ID:         "ep_filebacked",
		Title:      "File Backed Kokoro",
		ScriptText: "Good morning. Testing the real file-backed Kokoro engine path.",
		VoiceID:    "af_heart",
		Status:     episode.StatusPending,
		CreatedAt:  time.Now().UTC(),
	}
	if err := st.Create(ctx, ep); err != nil {
		t.Fatal(err)
	}

	eng := &tts.KokoroEngine{
		Bin:          kokoroBin,
		ModelDir:     modelDir,
		Speed:        1.0,
		Threads:      1,
		FFmpegBin:    ffmpegBin,
		DefaultVoice: tts.DefaultKokoroVoice,
	}
	w := &Worker{
		Store:        st,
		Storage:      blob,
		Engine:       eng,
		FFmpegBin:    ffmpegBin,
		DefaultVoice: tts.DefaultKokoroVoice,
	}

	if err := w.Process(ctx, ep.ID); err != nil {
		t.Fatalf("Worker.Process with KokoroEngine: %v", err)
	}

	got, err := st.Get(ctx, ep.ID)
	if err != nil {
		t.Fatal(err)
	}
	if got.Status != episode.StatusReady {
		t.Fatalf("status = %s, want READY (err=%q)", got.Status, got.ErrorMessage)
	}
	if got.FileSizeBytes != int64(len(beepBytes)) {
		t.Fatalf("FileSizeBytes = %d, want %d", got.FileSizeBytes, len(beepBytes))
	}
	if got.DurationSeconds != 12.34 {
		t.Fatalf("DurationSeconds = %v, want 12.34 (from ffprobe)", got.DurationSeconds)
	}

	// Verify ffprobe inspected the Kokoro temp episode.mp3 directly via the namedDiskFile branch
	// rather than copying into a podcaster-audio-*.mp3 fallback file.
	probedPath, err := os.ReadFile(probeLog)
	if err != nil {
		t.Fatalf("read ffprobe log: %v", err)
	}
	probed := strings.TrimSpace(string(probedPath))
	if !strings.HasSuffix(probed, "episode.mp3") {
		t.Fatalf("expected namedDiskFile path ending in episode.mp3, probed %q", probed)
	}

	obj, err := blob.Open(ctx, got.AudioURI)
	if err != nil {
		t.Fatalf("blob.Open(%s): %v", got.AudioURI, err)
	}
	defer obj.Close()
	stored, err := io.ReadAll(obj)
	if err != nil {
		t.Fatal(err)
	}
	if !bytes.Equal(stored, beepBytes) {
		t.Fatalf("stored audio bytes mismatch (got %d bytes, want %d bytes)", len(stored), len(beepBytes))
	}
}
