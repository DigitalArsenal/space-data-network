package node

import (
	"bufio"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"math/rand"
	"os"
	"path/filepath"
	"strings"
	"time"

	"github.com/spacedatanetwork/sdn-server/internal/ops"
	"github.com/spacedatanetwork/sdn-server/internal/update"
)

// A check tries at most three candidates to bound work on a broken index.
// Candidates beyond this budget wait for a later check.
const feedCandidateLimit = 3

// Three unsuccessful checks raise a warning; a clean check clears it.
const feedFailureAlertThreshold = 3

func resolvedCheckInterval(seconds int) time.Duration {
	if seconds <= 0 {
		return 6 * time.Hour
	}
	return time.Duration(seconds) * time.Second
}

func (s *UpdateSignalSubscriber) runFeedChecks(ctx context.Context, pendingFind *update.Pending, checkNow bool) {
	delay := s.deps.CheckDelay
	if delay <= 0 {
		delay = time.Minute + time.Duration(rand.Int63n(int64(4*time.Minute)))
	}
	if checkNow {
		// A pending signal was cleared at start: check the feed at once.
		delay = time.Second
	}
	if pendingFind != nil {
		// A feed-check find was waiting for its rollout due time when this
		// node stopped: check again at that time (the due time is kept).
		delay = max(time.Until(pendingFind.Due()), time.Second)
		log.Infof("Feed-check find %s resumes at its due time %s.", pendingFind.UpdateID, pendingFind.DueAt)
	}
	timer := time.NewTimer(delay)
	defer timer.Stop()
	alerts := time.NewTicker(5 * time.Second)
	defer alerts.Stop()
	consecutiveFailures := 0
	consecutiveInstallFailures := 0
	installAlertID := "feed-check:" + s.deps.Channel
	for {
		select {
		case <-ctx.Done():
			return
		case <-alerts.C:
			s.restoreFailedAlerts()
		case <-timer.C:
			err := s.runFeedCheck(ctx)
			var unavailable *feedReadError
			if errors.Is(err, errFeedCheckDeferred) || errors.Is(err, errFeedCheckHandedOff) {
				// Deferral or helper launch provides no evidence of a completed installation.
			} else if errors.As(err, &unavailable) {
				s.reportFailure("feed-check", "", err)
				consecutiveInstallFailures = 0
				consecutiveFailures++
				if consecutiveFailures >= feedFailureAlertThreshold {
					s.deps.Alerts.Raise(ops.KindUpdateFeedUnavailable, s.deps.Channel, ops.SeverityWarning, "Update feed cannot be read: "+err.Error())
				}
			} else if err != nil {
				consecutiveInstallFailures++
				var entryFailure *feedInstallError
				if !errors.As(err, &entryFailure) {
					s.reportFailure("feed-install", "", err)
				}
				if consecutiveInstallFailures >= feedFailureAlertThreshold {
					s.deps.Alerts.Raise(ops.KindUpdateFailed, installAlertID, ops.SeverityWarning, "Update feed installation failed: "+err.Error())
				}
			} else {
				consecutiveInstallFailures = 0
				s.deps.Alerts.Clear(ops.KindUpdateFailed, installAlertID)
				consecutiveFailures = 0
				s.deps.Alerts.Clear(ops.KindUpdateFeedUnavailable, s.deps.Channel)
				s.mu.Lock()
				for cause := range s.reportedFailures {
					if strings.HasPrefix(cause, "feed-check:") {
						delete(s.reportedFailures, cause)
					}
				}
				s.mu.Unlock()
			}
			interval := s.deps.CheckInterval
			offset := time.Duration(rand.Int63n(int64(interval/5) + 1))
			timer.Reset(interval + offset)
		}
	}
}

var errFeedCheckDeferred = errors.New("feed check deferred by an active update")
var errFeedCheckHandedOff = errors.New("feed check handed installation to the helper")

func (s *UpdateSignalSubscriber) checkFeed(ctx context.Context) error {
	return s.checkFeedWith(ctx, false)
}

// checkFeedWith is the feed check. immediate (a check-now) skips the rollout
// wait; everything else, the signature checks, the deploy lock, the prewarm and
// the helper hand-off, is the same code.
func (s *UpdateSignalSubscriber) checkFeedWith(ctx context.Context, immediate bool) (resultErr error) {
	if !s.claimFeed() {
		return errFeedCheckDeferred
	}
	succeeded := false
	updateID := ""
	var lastInstallErr error
	hadInstallFailure := false
	defer func() {
		if resultErr == nil && !hadInstallFailure {
			s.mu.Lock()
			for cause := range s.reportedFailures {
				if strings.HasPrefix(cause, "feed-install:") {
					delete(s.reportedFailures, cause)
				}
			}
			s.mu.Unlock()
		}
	}()
	operationCtx := ctx
	defer func() { s.finishUpgrade(operationCtx, succeeded, updateID) }()
	ctx, cancel := context.WithTimeout(ctx, signalFetchTimeout)
	defer cancel()
	state, err := update.LoadState(s.deps.Paths)
	if err != nil {
		return err
	}
	state = s.effectiveState(state)
	runningVersion := s.runningVersion()
	indexURL, err := update.ProviderFeedIndexURL(s.feed.String(), s.deps.Channel, s.platform(), s.arch())
	if err != nil {
		return err
	}
	raw, err := s.fetch(ctx, indexURL, 16<<20)
	if err != nil {
		return &feedReadError{operation: "fetch update index", err: err}
	}
	feed, err := update.ParseProviderFeed(raw)
	if err != nil {
		return &feedReadError{operation: "parse update index", err: err}
	}
	if state.Sequence == 0 && runningVersion != "" {
		seeded, seedErr := s.seedSequenceFromFeed(ctx, feed, state, runningVersion)
		if seedErr != nil {
			return seedErr
		}
		state = seeded
	}
	excluded := s.feedDeferredCandidates
	if excluded == nil {
		excluded = map[string]bool{}
	}
	s.feedDeferredCandidates = excluded
	for attempted := 0; attempted < feedCandidateLimit; attempted++ {
		entry, err := feed.Select(update.ProviderFeedSelection{
			Exclude: func(entry update.ProviderFeedUpdate) bool {
				return excluded[entry.UpdateID] || update.HasFailedUpdate(s.deps.Paths, entry.UpdateID)
			},
			Channel: s.deps.Channel, Platform: s.platform(), Arch: s.arch(), Kind: s.deps.Kind,
			CurrentSequence: state.Sequence, CurrentVersion: runningVersion,
		})
		if errors.Is(err, update.ErrNoCompatibleUpdate) {
			if attempted == 0 && len(excluded) > 0 {
				excluded = map[string]bool{}
				s.feedDeferredCandidates = excluded
				attempted--
				continue
			}
			s.feedDeferredCandidates = nil
			if lastInstallErr != nil {
				return lastInstallErr
			}
			// Binary is current: check the flow-bundle release channel (stack #3424).
			_, flowErr := s.checkFlowFeed(operationCtx, immediate)
			return flowErr
		}
		if err != nil {
			return err
		}
		excluded[entry.UpdateID] = true
		updateID = entry.UpdateID
		if err := entry.AssertUnderFeed(s.feed); err != nil {
			hadInstallFailure = true
			lastInstallErr = &feedInstallError{id: entry.UpdateID, err: err}
			s.reportFailure("feed-install", entry.UpdateID, err)
			continue
		}
		s.mu.Lock()
		claimed := s.handled[entry.UpdateID]
		previousRefusal := s.installRefusals[entry.UpdateID]
		if !claimed {
			s.handled[entry.UpdateID] = true
			// What this check installs: a signal that arrives meanwhile is
			// remembered only when it is newer (claimSignal).
			s.inflightSequence = max(s.inflightSequence, entry.Sequence)
		}
		s.mu.Unlock()
		if claimed {
			if previousRefusal != nil {
				hadInstallFailure = true
				lastInstallErr = previousRefusal
			}
			log.Debugf("feed update %s dropped: already handled", entry.UpdateID)
			continue
		}
		signal := update.SignalFromFeedEntry(*entry, s.feed.String(), s.deps.Now(), false)
		if immediate {
			if err := update.ClearPending(s.deps.Paths, ""); err != nil {
				log.Warnf("Update %s: cannot clear the pending record: %v", entry.UpdateID, err)
			}
			s.deps.Fleet.localChanged()
		} else if !s.waitForRollout(operationCtx, signal, nil, "feed-check") {
			if err := operationCtx.Err(); err != nil {
				return err
			}
			// Replaced by a newer signal, or withdrawn at its due time.
			s.feedDeferredCandidates = nil
			return errFeedCheckDeferred
		}
		if current, err := update.LoadState(s.deps.Paths); err == nil {
			current = s.effectiveState(current)
			if current.Sequence >= entry.Sequence {
				_ = update.ClearPending(s.deps.Paths, entry.UpdateID)
				s.feedDeferredCandidates = nil
				return nil
			}
			state = current
		}
		err = s.upgradeTriggered(operationCtx, signal, state, "feed-check")
		if err == nil {
			succeeded = true
			s.feedDeferredCandidates = nil
			_ = update.ClearPending(s.deps.Paths, entry.UpdateID)
			s.deps.Alerts.Clear(ops.KindUpdateFailed, entry.UpdateID)
			return errFeedCheckHandedOff
		}
		var refusal *update.StoreFormatRefusal
		if !errors.As(err, &refusal) {
			s.release(entry.UpdateID)
		}
		if errors.Is(err, update.ErrDeployLockBusy) {
			// Another deploy holds the box: not a failure. The next check tries again.
			s.feedDeferredCandidates = nil
			log.Infof("Update %s waits for the deploy lock: %v. The next feed check tries again.", entry.UpdateID, err)
			return fmt.Errorf("%w: %v", errFeedCheckDeferred, err)
		}
		lastInstallErr = &feedInstallError{id: entry.UpdateID, err: err}
		if refusal != nil {
			s.mu.Lock()
			if s.installRefusals == nil {
				s.installRefusals = make(map[string]error)
			}
			s.installRefusals[entry.UpdateID] = lastInstallErr
			s.mu.Unlock()
		}
		hadInstallFailure = true
		s.reportFailure("feed-install", entry.UpdateID, err)
	}
	return lastInstallErr
}

// Entry refusals are logged by candidate identity, once per cause.
type feedInstallError struct {
	id  string
	err error
}

func (e *feedInstallError) Error() string { return "update " + e.id + ": " + e.err.Error() }
func (e *feedInstallError) Unwrap() error { return e.err }

type feedReadError struct {
	operation string
	err       error
}

func (e *feedReadError) Error() string { return e.operation + ": " + e.err.Error() }
func (e *feedReadError) Unwrap() error { return e.err }

// claimFeed reserves the install without charging the swap interval for a download.
func (s *UpdateSignalSubscriber) claimFeed() bool {
	s.mu.Lock()
	defer s.mu.Unlock()
	if s.pendingUpgrade {
		log.Debug("feed check deferred: update in flight")
		return false
	}
	if s.deps.Now().Before(s.swapAllowedAtLocked()) {
		log.Debug("feed check deferred: minimum upgrade interval or hand-off retry backoff")
		return false
	}
	s.pendingUpgrade = true
	return true
}

// seedSequenceFromFeed seeds updates/state.json on a fresh bundle (sequence 0)
// from its own signed release manifest on the feed so the node neither
// reinstalls its current version nor considers older releases.
func (s *UpdateSignalSubscriber) seedSequenceFromFeed(ctx context.Context, feed *update.ProviderFeed, state *update.State, runningVersion string) (*update.State, error) {
	entry := feed.FindByVersion(s.deps.Channel, s.platform(), s.arch(), s.deps.Kind, runningVersion)
	manifestURL := ""
	fromIndex := false
	if entry != nil {
		if err := entry.AssertUnderFeed(s.feed); err != nil {
			log.Warnf("Seed installed sequence skipped for %s: %v", entry.UpdateID, err)
			return state, nil
		}
		manifestURL = entry.ManifestURL
		fromIndex = true
	} else {
		candidateURL, err := update.ProviderManifestURL(s.feed.String(), s.deps.Kind, s.deps.Channel, s.platform(), s.arch(), runningVersion)
		if err != nil || s.feed.Contains(candidateURL, "running build update manifest") != nil {
			return state, nil
		}
		manifestURL = candidateURL
	}
	raw, err := s.fetch(ctx, manifestURL, maxManifestFetchBytes)
	if err != nil {
		if fromIndex {
			return state, &feedReadError{operation: "fetch running build update manifest", err: err}
		}
		// Running version is not listed on the feed (e.g. local/dev build):
		// version-comparison guards still prevent downgrades.
		log.Debugf("seed installed sequence: running version %s manifest unavailable: %v", runningVersion, err)
		return state, nil
	}
	if fromIndex {
		parsed, parseErr := update.ParseManifest(raw)
		if parseErr != nil {
			return state, &feedReadError{operation: "parse running build update manifest", err: parseErr}
		}
		if err := entry.AssertMatchesPayload(parsed, 0); err != nil {
			return state, &feedReadError{operation: "verify running build update manifest", err: err}
		}
	}
	seeded, ok, seedErr := update.SeedStateFromSignedManifest(s.deps.Paths, raw, s.seedOptions(runningVersion))
	if seedErr != nil {
		if ok && seeded != nil {
			s.rememberSeededState(seeded)
			log.Warnf("Seeded installed sequence %d in memory for running version %s (could not write state: %v)", seeded.Sequence, runningVersion, seedErr)
			return seeded, nil
		}
		if fromIndex {
			return state, &feedReadError{operation: "verify running build update manifest", err: seedErr}
		}
		log.Debugf("seed installed sequence: running version %s manifest did not verify: %v", runningVersion, seedErr)
		return state, nil
	}
	if ok && seeded != nil {
		s.rememberSeededState(seeded)
		log.Infof("Seeded installed update sequence %d (%s version %s) from its signed manifest.", seeded.Sequence, seeded.UpdateID, seeded.Version)
		return seeded, nil
	}
	return state, nil
}

// The helper has one health budget plus all three stop-ladder bounds to take over
// without signalling progress. With the default 600-second health budget this is
// 730 seconds.
func (s *UpdateSignalSubscriber) handoffTimeout() time.Duration {
	if s.deps.HandoffTimeout > 0 {
		return s.deps.HandoffTimeout
	}
	health := s.deps.HealthTimeout
	if health <= 0 {
		health = 600 * time.Second
	}
	return health + update.DefaultStopGrace + update.DefaultStopEscalated + update.DefaultStopKilled
}

// handoffMaxTimeout is the hard upper bound while a live helper keeps reporting
// progress (e.g. preparing or waiting for stop under heavy load).
func (s *UpdateSignalSubscriber) handoffMaxTimeout() time.Duration {
	prewarm := s.deps.PrewarmTimeout
	if prewarm <= 0 {
		prewarm = defaultPrewarmTimeout
	}
	return s.handoffTimeout() + prewarm
}

func (s *UpdateSignalSubscriber) finishUpgrade(ctx context.Context, succeeded bool, updateID string) {
	s.mu.Lock()
	if succeeded {
		started := s.deps.Now()
		s.lastUpgrade = started
		s.mu.Unlock()
		go s.watchHandoff(ctx, updateID, started)
		return
	}
	// Keep the newest announcement reserved across the rate limit. A replay
	// that fails can receive another announcement without losing it to the floor.
	if s.pendingSignal != nil && ctx.Err() == nil {
		delay := s.swapAllowedAtLocked().Sub(s.deps.Now())
		if delay > 0 {
			log.Debugf("remembered update signal deferred for minimum upgrade interval: %s", delay)
			s.mu.Unlock()
			go func() {
				timer := time.NewTimer(delay)
				defer timer.Stop()
				select {
				case <-ctx.Done():
					return
				case <-timer.C:
					s.finishUpgrade(ctx, false, "")
				}
			}()
			return
		}
	}
	queued := s.pendingSignal
	if queued != nil && s.pendingSequence <= s.inflightSequence {
		// Never an older release after a newer one's attempt.
		log.Debugf("update signal: dropping remembered sequence %d, not newer than the attempted sequence %d", s.pendingSequence, s.inflightSequence)
		queued = nil
	}
	s.pendingSignal, s.pendingSequence, s.inflightSequence = nil, 0, 0
	s.pendingUpgrade = false
	s.mu.Unlock()
	if queued != nil && ctx.Err() == nil {
		s.handle(ctx, queued)
	}
}

// The first retry after a failed hand-off waits one minimum interval; each
// further consecutive failure doubles the wait, up to this bound.
const maxHandoffBackoff = 24 * time.Hour

func handoffBackoff(base time.Duration, failures int) time.Duration {
	if base <= 0 {
		base = time.Second
	}
	backoff := base
	for i := 1; i < failures && backoff < maxHandoffBackoff; i++ {
		backoff *= 2
	}
	return min(backoff, maxHandoffBackoff)
}

// swapAllowedAtLocked is the earliest time another swap may start: the minimum
// interval after the last swap, or the end of a hand-off retry backoff. The
// caller holds s.mu.
func (s *UpdateSignalSubscriber) swapAllowedAtLocked() time.Time {
	var at time.Time
	if !s.lastUpgrade.IsZero() {
		at = s.lastUpgrade.Add(s.deps.MinInterval)
	}
	if s.handoffRetryAt.After(at) {
		at = s.handoffRetryAt
	}
	return at
}

// watchHandoff waits for the helper to stop this daemon and take over. While
// the helper process is alive and updating updates/helper/progress.json (for
// example preparing a large bundle or waiting for stop under heavy machine
// load), the deadline follows its progress up to handoffMaxTimeout so a slow-
// but-working helper is not falsely reported as a failure.
func (s *UpdateSignalSubscriber) watchHandoff(ctx context.Context, updateID string, started time.Time) {
	timeout := s.handoffTimeout()
	maxDeadline := started.Add(s.handoffMaxTimeout())
	deadline := started.Add(timeout)
	for {
		wait := deadline.Sub(s.deps.Now())
		if wait > 0 {
			timer := time.NewTimer(wait)
			select {
			case <-ctx.Done():
				timer.Stop()
				return
			case <-timer.C:
			}
		}
		if ctx.Err() != nil {
			return
		}
		// If the helper already completed the swap (and did not fail/revert),
		// do not record a hand-off failure or release the lock out from under it.
		if state, err := update.LoadState(s.deps.Paths); err == nil && state.UpdateID == updateID && !update.HasFailedUpdate(s.deps.Paths, updateID) {
			s.clearUpdateAlert(updateID)
			return
		}
		prog, err := update.LoadHelperProgress(s.deps.Paths)
		if err == nil && prog != nil && prog.UpdateID == updateID && update.ProcessRunning(prog.PID) {
			now := s.deps.Now()
			sinceProgress := now.Sub(prog.UpdatedAt)
			if sinceProgress < timeout && now.Before(maxDeadline) {
				next := prog.UpdatedAt.Add(timeout)
				if next.After(maxDeadline) {
					next = maxDeadline
				}
				if next.After(now) {
					log.Infof("Update %s: helper pid %d is still working (phase %q, progress %s ago); extending hand-off wait.",
						updateID, prog.PID, prog.Phase, max(sinceProgress, 0).Round(time.Second))
					deadline = next
					continue
				}
			}
		}
		s.handoffTimedOut(ctx, updateID)
		return
	}
}

func (s *UpdateSignalSubscriber) clearUpdateAlert(updateID string) {
	s.mu.Lock()
	delete(s.handoffAlerts, updateID)
	s.mu.Unlock()
	s.deps.Alerts.Clear(ops.KindUpdateFailed, updateID)
}

// handoffTimedOut runs when this daemon is still serving after the hand-off
// bound. A daemon that accepted the update shutdown has stopped by then, so
// the helper never took over. Unless the helper applied the update or
// quarantined it itself, nothing was swapped: the same update is retried after
// a backoff that applies to every update, so a cause that repeats neither
// locks this release out nor moves the feed check on to older releases.
func (s *UpdateSignalSubscriber) handoffTimedOut(ctx context.Context, updateID string) {
	if state, stateErr := update.LoadState(s.deps.Paths); stateErr == nil && state.UpdateID == updateID && !update.HasFailedUpdate(s.deps.Paths, updateID) {
		// The helper applied this update cleanly while we were shutting down.
		s.clearUpdateAlert(updateID)
		return
	}
	err := fmt.Errorf("update %s: helper did not take over within %s; this daemon is still serving", updateID, s.handoffTimeout())
	installed := update.HasFailedUpdate(s.deps.Paths, updateID)
	if installed {
		// The helper applied or gated this update and quarantined it: keep the
		// quarantine, which only an operator clears.
		if quarantineErr := os.MkdirAll(filepath.Join(s.deps.Paths.Failed, updateID), 0o700); quarantineErr != nil {
			err = fmt.Errorf("%w; quarantine failed: %v", err, quarantineErr)
		}
	} else {
		now := s.deps.Now()
		s.mu.Lock()
		s.handoffFailures++
		failures := s.handoffFailures
		s.mu.Unlock()
		// The record keeps the count and the backoff across a restart.
		if record, recordErr := update.RecordHandoffFailure(s.deps.Paths, updateID, err.Error(), now); recordErr != nil {
			log.Warnf("Record failed update hand-off: %v", recordErr)
		} else if record.Failures > failures {
			failures = record.Failures
		}
		backoff := handoffBackoff(s.deps.MinInterval, failures)
		s.mu.Lock()
		s.handoffFailures = failures
		s.handoffRetryAt = now.Add(backoff)
		s.mu.Unlock()
		err = fmt.Errorf("%w; nothing was swapped; hand-off failure %d, next attempt after %s", err, failures, backoff)
	}
	if ledgerErr := update.RecordDeployLedgerEntry(s.deps.Paths, update.DeployLedgerEntry{
		Action: "handoff-failed", UpdateID: updateID, Reason: err.Error(),
	}); ledgerErr != nil {
		log.Warnf("Record failed update handoff: %v", ledgerErr)
	}
	s.reportFailure("handoff", updateID, err)
	s.mu.Lock()
	held := s.heldLock
	s.heldLock = nil
	if s.handoffAlerts == nil {
		s.handoffAlerts = make(map[string]bool)
	}
	s.handoffAlerts[updateID] = true
	s.mu.Unlock()
	held.Release("the helper did not take over")
	s.deps.Alerts.Raise(ops.KindUpdateFailed, updateID, ops.SeverityError, err.Error())
	s.release(updateID)
	s.finishUpgrade(ctx, false, "")
}

// restoreHandoffFailure reads the hand-off failure recorded before this
// daemon started (by the helper that stopped the previous daemon and then
// failed before the swap, or by the previous daemon's hand-off bound). Every
// swap waits for the same backoff a failure in this process would set, and the
// failure stays visible as an alert — unless the update (or a later one) has
// since been applied cleanly, in which case the stale failure record and alert
// are cleared.
func (s *UpdateSignalSubscriber) restoreHandoffFailure() {
	record, err := update.LoadHandoffFailure(s.deps.Paths)
	if err != nil {
		log.Warnf("Read update hand-off failure: %v", err)
		return
	}
	if record == nil {
		return
	}
	if s.handoffFailureSuperseded(record) {
		if clearErr := update.ClearHandoffFailure(s.deps.Paths); clearErr != nil {
			log.Warnf("Clear superseded update hand-off failure: %v", clearErr)
		}
		s.clearUpdateAlert(record.UpdateID)
		return
	}
	backoff := handoffBackoff(s.deps.MinInterval, record.Failures)
	retryAt := record.FailedAt.Add(backoff)
	s.mu.Lock()
	if record.Failures > s.handoffFailures {
		s.handoffFailures = record.Failures
	}
	if retryAt.After(s.handoffRetryAt) {
		s.handoffRetryAt = retryAt
	}
	if s.handoffAlerts == nil {
		s.handoffAlerts = make(map[string]bool)
	}
	s.handoffAlerts[record.UpdateID] = true
	s.mu.Unlock()
	reason := fmt.Sprintf("%s; nothing was swapped; hand-off failure %d, next attempt after %s (at %s)",
		record.Reason, record.Failures, backoff, retryAt.UTC().Format(time.RFC3339))
	log.Warnf("Update hand-off %s failed before this start: %s", record.UpdateID, reason)
	s.deps.Alerts.Raise(ops.KindUpdateFailed, record.UpdateID, ops.SeverityError, reason)
}

// handoffFailureSuperseded reports whether record's update (or any successful
// apply/health-passed at or after record.FailedAt) has already landed.
func (s *UpdateSignalSubscriber) handoffFailureSuperseded(record *update.HandoffFailure) bool {
	if record == nil {
		return false
	}
	if state, err := update.LoadState(s.deps.Paths); err == nil && state != nil {
		if state.UpdateID == record.UpdateID && !update.HasFailedUpdate(s.deps.Paths, record.UpdateID) {
			return true
		}
		if appliedAt, parseErr := time.Parse(time.RFC3339, strings.TrimSpace(state.AppliedAt)); parseErr == nil && !appliedAt.Before(record.FailedAt.Truncate(time.Second)) {
			return true
		}
	}
	return ledgerHasSuccessAfter(s.deps.Paths, record.UpdateID, record.FailedAt)
}

func ledgerHasSuccessAfter(paths update.Paths, updateID string, since time.Time) bool {
	file, err := os.Open(filepath.Join(paths.Root, "deploy-ledger.jsonl"))
	if err != nil {
		return false
	}
	defer file.Close()
	cutoff := since.Truncate(time.Second)
	reader := bufio.NewReaderSize(file, 64<<10)
	for {
		line, readErr := reader.ReadBytes('\n')
		var entry update.DeployLedgerEntry
		if len(line) <= 4<<20 && json.Unmarshal(line, &entry) == nil {
			if (entry.Action == "apply" || entry.Action == "health-passed") && (updateID == "" || entry.UpdateID == updateID) {
				if at, err := time.Parse(time.RFC3339, strings.TrimSpace(entry.RecordedAt)); err == nil && !at.Before(cutoff) {
					return true
				}
			}
		}
		if readErr != nil {
			return false
		}
	}
}

func (s *UpdateSignalSubscriber) reportFailure(trigger, id string, err error) {
	cause := trigger + ":" + id + ":" + err.Error()
	s.mu.Lock()
	reported := s.reportedFailures[cause]
	s.reportedFailures[cause] = true
	s.mu.Unlock()
	if !reported {
		log.Warnf("Update %s %s failed: %v", trigger, id, err)
	}
}

// restoreFailedAlerts reconciles health-gate reversals with subsequent installations.
func (s *UpdateSignalSubscriber) restoreFailedAlerts() {
	path := filepath.Join(s.deps.Paths.Root, "deploy-ledger.jsonl")
	info, err := os.Stat(path)
	if errors.Is(err, os.ErrNotExist) {
		return
	}
	if err != nil {
		log.Warnf("Read update ledger: %v", err)
		return
	}
	stateInfo, stateErr := os.Stat(s.deps.Paths.State)
	handoffInfo, handoffErr := os.Stat(filepath.Join(s.deps.Paths.Updates, "handoff-failure.json"))
	stamp := fmt.Sprintf("%v/%v/%v/%v/%v/%v/%v", info.ModTime(), info.Size(), info.Mode(), stateInfo, stateErr, handoffInfo, handoffErr)
	if stamp == s.alertFilesStamp {
		return
	}
	// Cache failures too; a file change permits a fresh attempt.
	s.alertFilesStamp = stamp
	file, err := os.Open(path)
	if err != nil {
		log.Warnf("Read update ledger: %v", err)
		return
	}
	defer file.Close()
	failures := map[string]update.DeployLedgerEntry{}
	reader := bufio.NewReaderSize(file, 64<<10)
	for {
		var line []byte
		oversized := false
		var readErr error
		for {
			fragment, more, err := reader.ReadLine()
			readErr = err
			if len(line)+len(fragment) > 4<<20 {
				oversized = true
				line = nil
			}
			if !oversized {
				line = append(line, fragment...)
			}
			if !more || err != nil {
				break
			}
		}
		if readErr != nil && !errors.Is(readErr, io.EOF) {
			log.Warnf("Read update ledger: %v", readErr)
			return
		}
		var entry update.DeployLedgerEntry
		if !oversized && json.Unmarshal(line, &entry) == nil {
			switch entry.Action {
			case "health-reverted", "revert-refused":
				failures[entry.UpdateID] = entry
			case "apply", "health-passed":
				if failed, ok := failures[entry.UpdateID]; ok && (entry.Action == "apply" || (failed.Version == entry.Version && entry.Sequence >= failed.Sequence)) {
					delete(failures, entry.UpdateID)
				}
			}
		}
		if errors.Is(readErr, io.EOF) {
			break
		}
	}
	state, err := update.LoadState(s.deps.Paths)
	if err != nil {
		log.Warnf("Read update state: %v", err)
		return
	}
	active := map[string]bool{}
	for id, failed := range failures {
		// A reverted update is history once the node runs at or past it; one
		// whose revert was refused is still running, until a newer build is.
		if failed.Action == "revert-refused" {
			if state.Sequence > failed.Sequence {
				continue
			}
		} else if state.Sequence >= failed.Sequence {
			continue
		}
		active[id] = true
		if !s.failedAlerts[id] {
			message := fmt.Sprintf("Update %s (%s) failed its health gate and was rolled back at %s: %s", id, failed.Version, failed.RecordedAt, failed.Reason)
			if failed.Action == "revert-refused" {
				message = fmt.Sprintf("Update %s (%s) failed its trial at %s and was NOT rolled back, so it keeps running: %s", id, failed.Version, failed.RecordedAt, failed.Reason)
			}
			s.deps.Alerts.Raise(ops.KindUpdateFailed, id, ops.SeverityError, message)
		}
	}
	for id := range s.failedAlerts {
		if !active[id] {
			s.deps.Alerts.Clear(ops.KindUpdateFailed, id)
		}
	}
	// A successful apply clears any stale hand-off or update_failed alert for
	// the installed release (unless it is currently active as revert-refused).
	if state.UpdateID != "" && !active[state.UpdateID] {
		s.clearUpdateAlert(state.UpdateID)
	}
	if record, hErr := update.LoadHandoffFailure(s.deps.Paths); hErr == nil {
		if record == nil {
			s.mu.Lock()
			var stale []string
			for id := range s.handoffAlerts {
				if !active[id] {
					stale = append(stale, id)
				}
			}
			for _, id := range stale {
				delete(s.handoffAlerts, id)
			}
			s.mu.Unlock()
			for _, id := range stale {
				s.deps.Alerts.Clear(ops.KindUpdateFailed, id)
			}
		} else if s.handoffFailureSuperseded(record) {
			_ = update.ClearHandoffFailure(s.deps.Paths)
			s.clearUpdateAlert(record.UpdateID)
		}
	}
	s.failedAlerts = active
	s.alertLedgerTime, s.alertLedgerSize = info.ModTime(), info.Size()
}
