package worker

import (
	"context"
	"errors"
	"fmt"
	"io"
	"log/slog"
	"os"
	"strconv"
	"strings"
	"time"

	"github.com/tvaroska/podcaster/internal/episode"
	"github.com/tvaroska/podcaster/internal/storage"
	"github.com/tvaroska/podcaster/internal/store"
	"github.com/tvaroska/podcaster/internal/tts"
)

const (
	defaultPublishAttempts   = 3
	defaultPublishRetryDelay = 100 * time.Millisecond
)

// Worker synthesizes an episode and publishes the enclosure.
type Worker struct {
	Store                  store.Store
	Storage                storage.Storage
	Engine                 tts.Engine
	FFmpegBin              string
	DefaultVoice           string
	MaxRetries             int
	PublishRetryDelay      time.Duration
	AllowReclaimProcessing bool
	Log                    *slog.Logger
}

func (w *Worker) logger() *slog.Logger {
	if w.Log != nil {
		return w.Log
	}
	return slog.Default()
}

// claim checks status and transitions the episode to PROCESSING.
// StatusFailed is terminal and is never re-claimed; Cloud Run task retries
// reclaim StatusProcessing using CLOUD_RUN_TASK_ATTEMPT > 0.
func (w *Worker) claim(ctx context.Context, id string, log *slog.Logger) (*episode.Episode, error) {
	// First, attempt standard transition from PENDING -> PROCESSING.
	ep, err := w.Store.CompareAndSwapStatus(ctx, id, episode.StatusPending, episode.StatusProcessing)
	if err == nil {
		log.Info("claimed PENDING episode")
		return ep, nil
	}
	if !errors.Is(err, store.ErrConflict) {
		return nil, fmt.Errorf("claim episode: %w", err)
	}

	// Status was not PENDING. Load current episode state.
	if ep == nil {
		var gerr error
		ep, gerr = w.Store.Get(ctx, id)
		if gerr != nil {
			return nil, fmt.Errorf("get episode: %w", gerr)
		}
	}

	switch ep.Status {
	case episode.StatusReady:
		log.Info("skip episode already READY")
		return nil, nil

	case episode.StatusFailed:
		if episode.IsCancelledMessage(ep.ErrorMessage) {
			log.Info("skip cancelled episode", "reason", ep.ErrorMessage)
		} else {
			log.Info("skip terminal FAILED episode", "error", ep.ErrorMessage)
		}
		return nil, nil

	case episode.StatusProcessing:
		attempt := os.Getenv("CLOUD_RUN_TASK_ATTEMPT")
		if (attempt != "" && attempt != "0") || w.AllowReclaimProcessing {
			now := time.Now().UTC()
			var errNoLongerProcessing = errors.New("episode no longer processing")
			reclaimed, merr := w.Store.MutateEpisode(ctx, id, func(cur *episode.Episode) error {
				if cur.Status != episode.StatusProcessing || episode.IsCancelledMessage(cur.ErrorMessage) {
					return errNoLongerProcessing
				}
				cur.ClaimedAt = &now
				return nil
			})
			if errors.Is(merr, errNoLongerProcessing) {
				log.Info("skip episode transitioned before reclaim")
				return nil, nil
			}
			if merr != nil {
				return nil, fmt.Errorf("reclaim processing episode: %w", merr)
			}
			log.Info("reclaiming PROCESSING episode on task retry", "attempt", attempt)
			return reclaimed, nil
		}
		log.Info("skip episode already in PROCESSING by another worker")
		return nil, nil

	default:
		log.Info("skip episode not in claimable state", "status", ep.Status)
		return nil, nil
	}
}

// Process fetches the episode, synthesizes audio, stores it, and marks READY.
func (w *Worker) Process(ctx context.Context, id string) error {
	log := w.logger().With("episode_id", id)
	ep, err := w.claim(ctx, id, log)
	if err != nil {
		return err
	}
	if ep == nil {
		return nil
	}

	voice := ep.VoiceID
	if voice == "" {
		voice = w.DefaultVoice
	}

	result, err := w.Engine.Synthesize(ctx, ep.ScriptText, voice)
	if err != nil {
		return w.fail(ctx, ep, fmt.Errorf("synthesize: %w", err))
	}
	defer result.Close()

	ext := result.Extension
	if ext == "" {
		ext = "mp3"
	}
	key := episode.AudioObjectKey(ep.ID, ext)

	var (
		audioPath string
		n         int64
		uploadR   io.Reader
	)
	type namedDiskFile interface {
		io.ReadSeeker
		Name() string
		Stat() (os.FileInfo, error)
	}
	if diskFile, ok := result.Reader.(namedDiskFile); ok {
		if st, statErr := diskFile.Stat(); statErr == nil && st.Mode().IsRegular() {
			if _, seekErr := diskFile.Seek(0, io.SeekStart); seekErr == nil {
				audioPath = diskFile.Name()
				n = st.Size()
				uploadR = diskFile
			}
		}
	}
	if audioPath == "" {
		tmp, err := os.CreateTemp("", "podcaster-audio-*."+ext)
		if err != nil {
			return w.fail(ctx, ep, err)
		}
		audioPath = tmp.Name()
		defer os.Remove(audioPath)

		n, err = io.Copy(tmp, result.Reader)
		closeErr := tmp.Close()
		if err != nil {
			return w.fail(ctx, ep, err)
		}
		if closeErr != nil {
			return w.fail(ctx, ep, closeErr)
		}
		f, err := os.Open(audioPath)
		if err != nil {
			return w.fail(ctx, ep, err)
		}
		defer f.Close()
		uploadR = f
	}

	duration := result.DurationSeconds
	if duration <= 0 && w.FFmpegBin != "" {
		if d, perr := tts.ProbeDuration(ctx, w.FFmpegBin, audioPath); perr == nil {
			duration = d
		} else {
			log.Warn("duration probe failed", "err", perr)
		}
	}
	if duration <= 0 {
		if b, rerr := os.ReadFile(audioPath); rerr == nil {
			duration = tts.MP3DurationSeconds(b)
		}
	}

	if err := w.Storage.Put(ctx, key, uploadR, n, result.ContentType); err != nil {
		return w.fail(ctx, ep, fmt.Errorf("store audio: %w", err))
	}

	now := time.Now().UTC()
	var errSkipPublish = errors.New("episode cancelled or no longer processing")
	delay := w.PublishRetryDelay
	if delay <= 0 {
		delay = defaultPublishRetryDelay
	}
	var (
		published *episode.Episode
		pubErr    error
	)
	for attempt := 0; attempt < defaultPublishAttempts; attempt++ {
		if attempt > 0 {
			time.Sleep(delay * time.Duration(1<<(attempt-1)))
		}
		pubCtx, cancel := context.WithTimeout(context.WithoutCancel(ctx), 5*time.Second)
		published, pubErr = w.Store.MutateEpisode(pubCtx, ep.ID, func(cur *episode.Episode) error {
			if cur.Status != episode.StatusProcessing || episode.IsCancelledMessage(cur.ErrorMessage) {
				return errSkipPublish
			}
			if len(result.Chapters) > 0 {
				cur.Chapters = mergeResolvedChapters(cur.Chapters, result.Chapters)
			}
			cur.Status = episode.StatusReady
			cur.AudioURI = key
			cur.FileSizeBytes = n
			cur.ContentType = result.ContentType
			cur.DurationSeconds = duration
			cur.PublishedAt = &now
			cur.ErrorMessage = ""
			return nil
		})
		cancel()
		if pubErr == nil || errors.Is(pubErr, errSkipPublish) || errors.Is(pubErr, store.ErrNotFound) {
			break
		}
		log.Warn("mark ready attempt failed", "attempt", attempt+1, "err", pubErr)
	}
	if errors.Is(pubErr, errSkipPublish) {
		log.Info("episode cancelled or transitioned during synthesis; skipping publish")
		return nil
	}
	if pubErr != nil {
		return w.fail(ctx, ep, fmt.Errorf("mark ready: %w", pubErr))
	}
	log.Info("episode published", "bytes", n, "duration", duration, "key", key, "chapters", len(published.Chapters))
	return nil
}

func mergeResolvedChapters(existing, resolved []episode.Chapter) []episode.Chapter {
	byTitle := make(map[string]episode.Chapter, len(existing))
	for _, ch := range existing {
		key := strings.ToLower(strings.TrimSpace(ch.Title))
		if key != "" {
			byTitle[key] = ch
		}
	}
	out := make([]episode.Chapter, len(resolved))
	for i, ch := range resolved {
		if prev, ok := byTitle[strings.ToLower(strings.TrimSpace(ch.Title))]; ok {
			if ch.URL == "" {
				ch.URL = prev.URL
			}
			if ch.ImageURL == "" {
				ch.ImageURL = prev.ImageURL
			}
		}
		out[i] = ch
	}
	return out
}

func (w *Worker) retryAttemptPending() (int, bool) {
	if w.MaxRetries <= 0 {
		return 0, false
	}
	raw := strings.TrimSpace(os.Getenv("CLOUD_RUN_TASK_ATTEMPT"))
	if raw == "" {
		return 0, false
	}
	attempt, err := strconv.Atoi(raw)
	if err != nil || attempt < 0 {
		return 0, false
	}
	return attempt, attempt < w.MaxRetries
}

func (w *Worker) fail(ctx context.Context, ep *episode.Episode, cause error) error {
	failCtx, cancel := context.WithTimeout(context.WithoutCancel(ctx), 5*time.Second)
	defer cancel()
	attempt, retrying := w.retryAttemptPending()
	var errKeepTerminal = errors.New("preserve terminal status")
	_, err := w.Store.MutateEpisode(failCtx, ep.ID, func(cur *episode.Episode) error {
		if cur.Status == episode.StatusReady || cur.Status == episode.StatusFailed {
			return errKeepTerminal
		}
		if retrying {
			// Keep status PROCESSING while a Cloud Run retry can still claim it so
			// REST and MCP never advertise terminal FAILED before retries exhaust.
			cur.Status = episode.StatusProcessing
			cur.ErrorMessage = fmt.Sprintf("attempt %d failed (retrying): %v", attempt+1, cause)
			return nil
		}
		cur.Status = episode.StatusFailed
		cur.ErrorMessage = cause.Error()
		return nil
	})
	if err != nil && !errors.Is(err, errKeepTerminal) {
		w.logger().Error("failed to persist failure status", "episode_id", ep.ID, "retrying", retrying, "err", err, "cause", cause)
	}
	return cause
}
