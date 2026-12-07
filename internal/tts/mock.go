package tts

import (
	"bytes"
	"context"
	"fmt"
	"io"
)

// MockEngine returns a canned MP3 for every request. Used in tests and local
// development when Kokoro or Piper is not installed.
type MockEngine struct {
	MP3 []byte
}

func (m *MockEngine) Synthesize(_ context.Context, text, _ string) (*Result, error) {
	if text == "" {
		return nil, fmt.Errorf("empty text")
	}
	payload := m.MP3
	if len(payload) == 0 {
		payload = embeddedBeep
	}
	if len(payload) == 0 {
		return nil, fmt.Errorf("mock tts has no fixture audio")
	}
	return &Result{
		Reader:          io.NopCloser(bytes.NewReader(payload)),
		ContentType:     "audio/mpeg",
		Extension:       "mp3",
		DurationSeconds: MP3DurationSeconds(payload),
	}, nil
}
