package worker

import (
	"context"
	"errors"
	"fmt"
	"io"
	"log/slog"
	"os"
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
	Store             store.Store
	Storage           storage.Storage
	Engine            tts.Engine
	FFmpegBin         string
	DefaultVoice      string
	MaxRetries        int
	TaskAttempt       int
	PublishRetryDelay time.Duration
	Log               *slog.Logger
}

func (w *Worker) logger() *slog.Logger {
	if w.Log != nil {
		return w.Log
	}
	return slog.Default()
}

// claim checks status and transitions the episode to PROCESSING.
// StatusFailed is terminal and is never re-claimed; retry attempts
// reclaim StatusProcessing when TaskAttempt > 0.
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
		if w.TaskAttempt > 0 {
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
			log.Info("reclaiming PROCESSING episode on task retry", "attempt", w.TaskAttempt)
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

	var (
		key              string
		n                int64
		contentType      string
		duration         float64
		resolvedChapters []episode.Chapter
		createdBlob      bool
	)

	// Reuse a surviving immutable audio blob from an earlier attempt so retries never
	// publish mismatched size, duration, or chapter timestamps against existing audio.
	if existingKey, size, ct, dur, ok := w.reuseExistingAudio(ctx, ep, log); ok {
		key = existingKey
		n = size
		contentType = ct
		duration = dur
	} else {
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
		key = episode.AudioObjectKey(ep.ID, ext)
		contentType = result.ContentType
		resolvedChapters = result.Chapters

		var (
			audioPath string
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

		duration = result.DurationSeconds
		if duration <= 0 {
			duration = w.probeAudioFileDuration(ctx, audioPath, log)
		}

		// Re-check episode state right before upload so cancelled or already-published
		// episodes do not write orphaned audio objects to storage.
		checkCtx, checkCancel := context.WithTimeout(context.WithoutCancel(ctx), 5*time.Second)
		cur, gerr := w.Store.Get(checkCtx, ep.ID)
		checkCancel()
		if errors.Is(gerr, store.ErrNotFound) {
			log.Info("episode missing before audio upload; skipping upload")
			return nil
		}
		if gerr == nil && (cur.Status != episode.StatusProcessing || episode.IsCancelledMessage(cur.ErrorMessage)) {
			log.Info("episode cancelled or transitioned before audio upload; skipping upload", "status", cur.Status)
			return nil
		}

		if err := w.Storage.Put(ctx, key, uploadR, n, contentType); err != nil {
			return w.fail(ctx, ep, fmt.Errorf("store audio: %w", err))
		}
		createdBlob = true

		// Verify the winning immutable blob matches our upload; if a concurrent attempt
		// won storage first, reconcile size/duration from that blob and drop our chapters.
		if storedSize, storedCT, storedDur, raced := w.reconcileUploadedAudio(ctx, key, n, log); raced {
			n = storedSize
			if storedCT != "" {
				contentType = storedCT
			}
			duration = storedDur
			resolvedChapters = nil
			createdBlob = false
		}
	}

	now := time.Now().UTC()
	var errSkipPublish = errors.New("episode cancelled or no longer processing")
	delay := w.PublishRetryDelay
	if delay <= 0 {
		delay = defaultPublishRetryDelay
	}
	var (
		published        *episode.Episode
		pubErr           error
		skippedStatus    episode.Status
		skippedCancelled bool
	)
	for attempt := 0; attempt < defaultPublishAttempts; attempt++ {
		if attempt > 0 {
			time.Sleep(delay * time.Duration(1<<(attempt-1)))
		}
		pubCtx, cancel := context.WithTimeout(context.WithoutCancel(ctx), 5*time.Second)
		published, pubErr = w.Store.MutateEpisode(pubCtx, ep.ID, func(cur *episode.Episode) error {
			if cur.Status != episode.StatusProcessing || episode.IsCancelledMessage(cur.ErrorMessage) {
				skippedStatus = cur.Status
				skippedCancelled = episode.IsCancelledMessage(cur.ErrorMessage)
				return errSkipPublish
			}
			if len(resolvedChapters) > 0 {
				cur.Chapters = mergeResolvedChapters(cur.Chapters, resolvedChapters)
			}
			cur.Status = episode.StatusReady
			cur.AudioURI = key
			cur.FileSizeBytes = n
			cur.ContentType = contentType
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
		// Delete a newly uploaded blob only on terminal cancellation; never delete on
		// PENDING (where Reconcile expects the next worker to reuse it) or READY.
		if createdBlob && skippedStatus == episode.StatusFailed && skippedCancelled && w.Storage != nil {
			delCtx, delCancel := context.WithTimeout(context.WithoutCancel(ctx), 5*time.Second)
			if derr := w.Storage.Delete(delCtx, key); derr != nil && !errors.Is(derr, storage.ErrNotFound) {
				log.Warn("failed to delete orphaned audio after cancel", "key", key, "err", derr)
			}
			delCancel()
		}
		log.Info("episode cancelled or transitioned during synthesis; skipping publish", "status", skippedStatus)
		return nil
	}
	if pubErr != nil {
		return w.fail(ctx, ep, fmt.Errorf("mark ready: %w", pubErr))
	}
	log.Info("episode published", "bytes", n, "duration", duration, "key", key, "chapters", len(published.Chapters))
	return nil
}

func (w *Worker) reuseExistingAudio(ctx context.Context, ep *episode.Episode, log *slog.Logger) (key string, size int64, contentType string, duration float64, ok bool) {
	if w.Storage == nil {
		return "", 0, "", 0, false
	}
	candidate := ep.AudioURI
	if candidate == "" {
		candidate = episode.AudioObjectKey(ep.ID, "mp3")
	}
	obj, err := w.Storage.Open(ctx, candidate)
	if err != nil {
		return "", 0, "", 0, false
	}
	defer obj.Close()
	meta := obj.Stat()
	if meta.Size <= 0 {
		return "", 0, "", 0, false
	}
	ct := meta.ContentType
	if ct == "" {
		ct = "audio/mpeg"
	}
	dur := w.measureObjectDuration(ctx, obj, candidate, log)
	log.Info("reusing surviving immutable audio object", "key", candidate, "bytes", meta.Size, "duration", dur)
	return candidate, meta.Size, ct, dur, true
}

func (w *Worker) reconcileUploadedAudio(ctx context.Context, key string, expectedSize int64, log *slog.Logger) (size int64, contentType string, duration float64, raced bool) {
	if w.Storage == nil {
		return 0, "", 0, false
	}
	checkCtx, cancel := context.WithTimeout(context.WithoutCancel(ctx), 10*time.Second)
	defer cancel()
	obj, err := w.Storage.Open(checkCtx, key)
	if err != nil {
		return 0, "", 0, false
	}
	defer obj.Close()
	meta := obj.Stat()
	if meta.Size <= 0 || meta.Size == expectedSize {
		return 0, "", 0, false
	}
	dur := w.measureObjectDuration(checkCtx, obj, key, log)
	log.Info("reconciled episode metadata with winning immutable audio object", "key", key, "uploaded_bytes", expectedSize, "stored_bytes", meta.Size, "duration", dur)
	return meta.Size, meta.ContentType, dur, true
}

func (w *Worker) probeAudioFileDuration(ctx context.Context, audioPath string, log *slog.Logger) float64 {
	var duration float64
	if w.FFmpegBin != "" {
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
	return duration
}

func (w *Worker) measureObjectDuration(ctx context.Context, obj storage.Object, key string, log *slog.Logger) float64 {
	ext := "mp3"
	if dot := strings.LastIndex(key, "."); dot >= 0 && dot+1 < len(key) {
		ext = key[dot+1:]
	}
	tmp, err := os.CreateTemp("", "podcaster-existing-*."+ext)
	if err != nil {
		log.Warn("create temp file for existing audio duration probe failed", "err", err)
		return 0
	}
	tmpPath := tmp.Name()
	defer os.Remove(tmpPath)
	_, copyErr := io.Copy(tmp, obj)
	closeErr := tmp.Close()
	if copyErr != nil || closeErr != nil {
		log.Warn("read existing audio for duration probe failed", "copy_err", copyErr, "close_err", closeErr)
		return 0
	}
	return w.probeAudioFileDuration(ctx, tmpPath, log)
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
	if w.MaxRetries <= 0 || w.TaskAttempt < 0 {
		return 0, false
	}
	return w.TaskAttempt, w.TaskAttempt < w.MaxRetries
}

func (w *Worker) fail(ctx context.Context, ep *episode.Episode, cause error) error {
	failCtx, cancel := context.WithTimeout(context.WithoutCancel(ctx), 5*time.Second)
	defer cancel()
	attempt, retrying := w.retryAttemptPending()
	var errKeepTerminal = errors.New("preserve terminal status")
	_, err := w.Store.MutateEpisode(failCtx, ep.ID, func(cur *episode.Episode) error {
		if cur.Status != episode.StatusProcessing {
			return errKeepTerminal
		}
		// Fence stale workers when Reconcile + a newer worker have already advanced ClaimedAt.
		if ep.ClaimedAt != nil && cur.ClaimedAt != nil && !cur.ClaimedAt.Equal(*ep.ClaimedAt) {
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
