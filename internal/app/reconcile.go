package app

import (
	"context"
	"errors"
	"fmt"
	"strings"
	"time"

	"github.com/tvaroska/podcaster/internal/config"
	"github.com/tvaroska/podcaster/internal/episode"
	"github.com/tvaroska/podcaster/internal/store"
)

const (
	// DefaultMaxDispatches caps total synthesis job dispatches per episode before
	// Reconcile marks a persistently crashing or undeliverable episode FAILED.
	DefaultMaxDispatches = 3
	reconcilePageSize    = 100
)

var errReconcileSkip = errors.New("reconcile skip")

func (a *App) maxDispatches() int {
	if a.MaxDispatches > 0 {
		return a.MaxDispatches
	}
	return DefaultMaxDispatches
}

func (a *App) listAllByStatus(ctx context.Context, st episode.Status) ([]*episode.Episode, error) {
	var (
		all    []*episode.Episode
		seen   = make(map[string]struct{})
		offset = 0
	)
	for {
		if err := ctx.Err(); err != nil {
			return all, err
		}
		page, err := a.Store.List(ctx, episode.ListFilter{
			Status: st,
			Limit:  reconcilePageSize,
			Offset: offset,
		})
		if err != nil {
			return all, err
		}
		for _, ep := range page {
			if _, ok := seen[ep.ID]; ok {
				continue
			}
			seen[ep.ID] = struct{}{}
			all = append(all, ep)
		}
		if len(page) < reconcilePageSize {
			return all, nil
		}
		offset += len(page)
	}
}

// Reconcile sweeps the store for stranded episodes across server restarts or worker crashes.
// Episodes stuck in PROCESSING past the retry window are reset to PENDING (or marked FAILED
// once MaxDispatches is exhausted), and eligible PENDING episodes are atomically leased and re-enqueued.
func (a *App) Reconcile(ctx context.Context) error {
	log := a.logger()
	if a.Store == nil {
		return nil
	}

	var procCutoff, pendCutoff time.Time
	if a.Cfg != nil && a.Cfg.JobBackend == config.BackendCloudRun {
		timeout := a.Cfg.WorkerTimeout
		if timeout <= 0 {
			timeout = 30 * time.Minute
		}
		maxRetries := a.Cfg.WorkerMaxRetries
		if maxRetries < 0 {
			maxRetries = 0
		}
		now := time.Now().UTC()
		procCutoff = now.Add(-time.Duration(maxRetries+1) * timeout)
		pendCutoff = now.Add(-timeout)
	}
	maxDispatches := a.maxDispatches()

	// Collect all PROCESSING rows before mutating so status changes do not shift pagination offsets.
	procList, err := a.listAllByStatus(ctx, episode.StatusProcessing)
	if err != nil {
		log.Warn("reconcile: list PROCESSING episodes failed", "err", err)
	}
	for _, ep := range procList {
		if ctx.Err() != nil {
			return ctx.Err()
		}
		ref := ep.CreatedAt
		if ep.ClaimedAt != nil && !ep.ClaimedAt.IsZero() {
			ref = *ep.ClaimedAt
		}
		if !procCutoff.IsZero() && !ref.IsZero() && ref.After(procCutoff) {
			continue
		}
		var failedTerminal bool
		_, merr := a.Store.MutateEpisode(ctx, ep.ID, func(cur *episode.Episode) error {
			failedTerminal = false
			if cur.Status != episode.StatusProcessing {
				return errReconcileSkip
			}
			curRef := cur.CreatedAt
			if cur.ClaimedAt != nil && !cur.ClaimedAt.IsZero() {
				curRef = *cur.ClaimedAt
			}
			if !procCutoff.IsZero() && !curRef.IsZero() && curRef.After(procCutoff) {
				return errReconcileSkip
			}
			if cur.DispatchCount >= maxDispatches {
				cur.Status = episode.StatusFailed
				cur.ErrorMessage = fmt.Sprintf("exceeded maximum synthesis dispatch attempts (%d)", maxDispatches)
				failedTerminal = true
				return nil
			}
			cur.Status = episode.StatusPending
			return nil
		})
		if errors.Is(merr, errReconcileSkip) || errors.Is(merr, store.ErrNotFound) {
			continue
		}
		if merr != nil {
			log.Warn("reconcile: failed to reset PROCESSING episode", "episode_id", ep.ID, "err", merr)
			continue
		}
		if failedTerminal {
			log.Warn("reconcile: marked stranded episode FAILED after dispatch limit", "episode_id", ep.ID, "max_dispatches", maxDispatches)
		} else {
			log.Info("reconcile: reset stranded PROCESSING episode to PENDING", "episode_id", ep.ID)
		}
	}

	if a.Jobs == nil {
		return nil
	}

	return a.reconcilePending(ctx, pendCutoff, false)
}

// ReconcileDeferred re-enqueues only PENDING episodes whose previous dispatch failed
// (marked with enqueueFailurePrefix), leaving in-flight and already-queued rows untouched.
func (a *App) ReconcileDeferred(ctx context.Context) error {
	if a.Store == nil || a.Jobs == nil {
		return nil
	}
	return a.reconcilePending(ctx, time.Time{}, true)
}

func (a *App) reconcilePending(ctx context.Context, pendCutoff time.Time, onlyDeferred bool) error {
	log := a.logger()
	maxDispatches := a.maxDispatches()

	// Collect all PENDING rows before mutating/leasing so transitions do not shift pagination offsets.
	pendList, err := a.listAllByStatus(ctx, episode.StatusPending)
	stillDeferred := false
	if err != nil {
		log.Warn("reconcile: list PENDING episodes failed", "err", err)
		if onlyDeferred {
			stillDeferred = true
		}
	}
	for _, ep := range pendList {
		if ctx.Err() != nil {
			if stillDeferred || onlyDeferred {
				a.hasDeferred.Store(true)
			}
			return ctx.Err()
		}
		deferred := strings.HasPrefix(ep.ErrorMessage, enqueueFailurePrefix)
		if onlyDeferred && !deferred {
			continue
		}
		ref := ep.CreatedAt
		if ep.ClaimedAt != nil && !ep.ClaimedAt.IsZero() {
			ref = *ep.ClaimedAt
		}
		if !deferred && !pendCutoff.IsZero() && !ref.IsZero() && ref.After(pendCutoff) {
			continue
		}

		// Atomically claim the dispatch window and increment DispatchCount before calling
		// Jobs.Enqueue so concurrent replicas cannot double-dispatch the same row.
		var (
			shouldEnqueue  bool
			failedTerminal bool
			wasDeferred    bool
		)
		_, merr := a.Store.MutateEpisode(ctx, ep.ID, func(cur *episode.Episode) error {
			shouldEnqueue = false
			failedTerminal = false
			wasDeferred = false
			if cur.Status != episode.StatusPending {
				return errReconcileSkip
			}
			curDeferred := strings.HasPrefix(cur.ErrorMessage, enqueueFailurePrefix)
			if onlyDeferred && !curDeferred {
				return errReconcileSkip
			}
			curRef := cur.CreatedAt
			if cur.ClaimedAt != nil && !cur.ClaimedAt.IsZero() {
				curRef = *cur.ClaimedAt
			}
			if !curDeferred && !pendCutoff.IsZero() && !curRef.IsZero() && curRef.After(pendCutoff) {
				return errReconcileSkip
			}
			if cur.DispatchCount >= maxDispatches {
				cur.Status = episode.StatusFailed
				cur.ErrorMessage = fmt.Sprintf("exceeded maximum synthesis dispatch attempts (%d)", maxDispatches)
				failedTerminal = true
				return nil
			}
			cur.DispatchCount++
			if curDeferred {
				cur.ErrorMessage = ""
				wasDeferred = true
			}
			if !pendCutoff.IsZero() {
				dispatchedAt := time.Now().UTC()
				cur.ClaimedAt = &dispatchedAt
			}
			shouldEnqueue = true
			return nil
		})
		if errors.Is(merr, errReconcileSkip) || errors.Is(merr, store.ErrNotFound) {
			continue
		}
		if merr != nil {
			log.Warn("reconcile: failed to claim PENDING dispatch lease", "episode_id", ep.ID, "err", merr)
			continue
		}
		if failedTerminal {
			log.Warn("reconcile: marked PENDING episode FAILED after dispatch limit", "episode_id", ep.ID, "max_dispatches", maxDispatches)
			continue
		}
		if !shouldEnqueue {
			continue
		}

		log.Info("reconcile: re-enqueueing PENDING episode", "episode_id", ep.ID, "deferred", wasDeferred)
		if qerr := a.Jobs.Enqueue(ctx, ep.ID); qerr != nil {
			log.Warn("reconcile: failed to enqueue episode", "episode_id", ep.ID, "err", qerr)
			stillDeferred = true
			msg := enqueueFailurePrefix + qerr.Error()
			ctxCancelled := ctx.Err() != nil
			saveCtx, cancel := context.WithTimeout(context.WithoutCancel(ctx), 5*time.Second)
			_, _ = a.Store.MutateEpisode(saveCtx, ep.ID, func(cur *episode.Episode) error {
				if cur.Status != episode.StatusPending {
					return errReconcileSkip
				}
				cur.ErrorMessage = msg
				if ctxCancelled && cur.DispatchCount > 0 {
					cur.DispatchCount--
				}
				return nil
			})
			cancel()
		}
	}
	if stillDeferred {
		a.hasDeferred.Store(true)
	}
	return nil
}
