package tts

import (
	"bytes"
	"context"
	"fmt"
	"os"
	"os/exec"
	"path/filepath"
	"strings"
)

// PiperEngine shells out to the Piper TTS binary, then encodes WAV → MP3.
type PiperEngine struct {
	Bin          string
	Model        string
	Config       string
	FFmpegBin    string
	DefaultVoice string
	Phonetics    []PhoneticEntry
}

func (p *PiperEngine) Synthesize(ctx context.Context, text, voiceID string) (*Result, error) {
	chunks := PreprocessWithOptions(text, PreprocessOptions{Overlay: p.Phonetics})
	if len(chunks) == 0 {
		return nil, fmt.Errorf("empty text after preprocessing")
	}
	model := p.Model
	cfg := p.Config
	if voiceID != "" && voiceID != p.DefaultVoice {
		if strings.Contains(voiceID, "..") {
			return nil, fmt.Errorf("invalid voice_id %q", voiceID)
		}
		// Allow a voice_id to be an alternate model path or basename.
		if strings.Contains(voiceID, "/") || strings.Contains(voiceID, string(os.PathSeparator)) || strings.HasSuffix(voiceID, ".onnx") {
			model = voiceID
		} else {
			model = filepath.Join(filepath.Dir(p.Model), voiceID+".onnx")
		}
		candidateCfg := model + ".json"
		if p.Config != "" {
			cfg = candidateCfg
		} else if _, err := os.Stat(candidateCfg); err == nil {
			cfg = candidateCfg
		} else {
			cfg = ""
		}
	}

	tmp, err := os.MkdirTemp("", "podcaster-piper-*")
	if err != nil {
		return nil, err
	}
	wavs := make([]string, 0, len(chunks))
	for i, chunk := range chunks {
		wav := filepath.Join(tmp, fmt.Sprintf("part-%04d.wav", i))
		if err := p.runPiper(ctx, chunk.Text, model, cfg, wav); err != nil {
			_ = os.RemoveAll(tmp)
			return nil, err
		}
		wavs = append(wavs, wav)
	}
	chapters := resolveChunkChapters(chunks, wavs)
	srcWAV := wavs[0]
	if len(wavs) > 1 {
		combined := filepath.Join(tmp, "combined.wav")
		if err := ConcatWAV(ctx, p.FFmpegBin, wavs, combined); err != nil {
			_ = os.RemoveAll(tmp)
			return nil, err
		}
		for _, w := range wavs {
			_ = os.Remove(w)
		}
		srcWAV = combined
	}
	mp3 := filepath.Join(tmp, "episode.mp3")
	if err := EncodeMP3(ctx, p.FFmpegBin, srcWAV, mp3); err != nil {
		_ = os.RemoveAll(tmp)
		return nil, err
	}
	_ = os.Remove(srcWAV)
	f, err := os.Open(mp3)
	if err != nil {
		_ = os.RemoveAll(tmp)
		return nil, err
	}
	return &Result{
		Reader: &tmpFile{
			File: f,
			dir:  tmp,
		},
		ContentType: "audio/mpeg",
		Extension:   "mp3",
		Chapters:    chapters,
	}, nil
}

func (p *PiperEngine) runPiper(ctx context.Context, text, model, cfg, wav string) error {
	args := []string{
		"--model", model,
		"--sentence_silence", "0.35",
		"--length_scale", "1.05",
		"--output_file", wav,
	}
	if cfg != "" {
		args = append(args, "--config", cfg)
	}
	cmd := exec.CommandContext(ctx, p.Bin, args...)
	cmd.Stdin = strings.NewReader(text)
	var stderr bytes.Buffer
	cmd.Stderr = &stderr
	if err := cmd.Run(); err != nil {
		return fmt.Errorf("piper: %w (%s)", err, strings.TrimSpace(stderr.String()))
	}
	st, err := os.Stat(wav)
	if err != nil {
		return fmt.Errorf("piper produced no wav: %w", err)
	}
	if st.Size() == 0 {
		return fmt.Errorf("piper produced empty wav")
	}
	return nil
}

type tmpFile struct {
	*os.File
	dir string
}

func (t *tmpFile) Close() error {
	err := t.File.Close()
	_ = os.RemoveAll(t.dir)
	return err
}
