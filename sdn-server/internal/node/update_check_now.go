package node

import (
	"context"
	"encoding/json"
	"errors"
	"os"
	"path/filepath"
	"time"
)

// The feed check's state: when it last ran, what triggered it and what it found.
// It answers `update check-now`, the fleet status, and "why did that node not
// update" without a log search (stack #3078).

const feedCheckStatusFile = "feed-check.json"
const feedCheckStatusSchema = "org.spacedatanetwork.update.feed-check.v1"

// FeedCheckStatus is one feed check's record.
type FeedCheckStatus struct {
	Schema string `json:"schema"`
	// State is "idle" or "running".
	State string `json:"state"`
	// Trigger is "periodic" or "check-now".
	Trigger    string `json:"trigger,omitempty"`
	StartedAt  string `json:"started_at,omitempty"`
	FinishedAt string `json:"finished_at,omitempty"`
	// Result is "current" (nothing newer on the feed), "installing" (an update
	// was handed to the helper), "deferred" (an update or the deploy lock held
	// the check back; it retries at the next check), "feed-unreachable" or
	// "failed".
	Result string `json:"result,omitempty"`
	Detail string `json:"detail,omitempty"`
}

type feedCheckState struct {
	FeedCheckStatus
}

// FeedCheckStatus is the state of the node's feed check.
func (s *UpdateSignalSubscriber) FeedCheckStatus() FeedCheckStatus {
	s.mu.Lock()
	defer s.mu.Unlock()
	status := s.check.FeedCheckStatus
	status.Schema = feedCheckStatusSchema
	if status.State == "" {
		status.State = "idle"
		if saved, err := readFeedCheckFile(s.deps.Paths.Updates); err == nil && saved != nil {
			status = *saved
			status.State = "idle"
		}
	}
	return status
}

// CheckNow runs the feed check at once, on the same path as the periodic one:
// the same index, signature checks, deploy lock and prewarm. It skips only the
// rollout wait (an operator asked for it now). It returns false when a check is
// already running. The result is in FeedCheckStatus.
func (s *UpdateSignalSubscriber) CheckNow() (FeedCheckStatus, bool) {
	s.mu.Lock()
	if s.check.State == "running" {
		status := s.check.FeedCheckStatus
		s.mu.Unlock()
		return status, false
	}
	ctx := s.runCtx
	if ctx == nil {
		s.mu.Unlock()
		return FeedCheckStatus{Schema: feedCheckStatusSchema, State: "idle", Result: "failed", Detail: "the update lane is not running"}, false
	}
	s.check.FeedCheckStatus = FeedCheckStatus{
		State: "running", Trigger: "check-now", StartedAt: s.deps.Now().UTC().Format(time.RFC3339),
	}
	status := s.check.FeedCheckStatus
	s.mu.Unlock()
	go func() { s.finishFeedCheck(ctx, "check-now", status.StartedAt, s.checkFeedWith(ctx, true)) }()
	return status, true
}

// runFeedCheck is one periodic check, with its state recorded.
func (s *UpdateSignalSubscriber) runFeedCheck(ctx context.Context) error {
	started := s.deps.Now().UTC().Format(time.RFC3339)
	s.mu.Lock()
	if s.check.State == "running" {
		s.mu.Unlock()
		return errFeedCheckDeferred
	}
	s.check.FeedCheckStatus = FeedCheckStatus{State: "running", Trigger: "periodic", StartedAt: started}
	s.mu.Unlock()
	err := s.checkFeedWith(ctx, false)
	s.finishFeedCheck(ctx, "periodic", started, err)
	return err
}

func (s *UpdateSignalSubscriber) finishFeedCheck(ctx context.Context, trigger, started string, err error) {
	status := FeedCheckStatus{
		Schema: feedCheckStatusSchema, State: "idle", Trigger: trigger, StartedAt: started,
		FinishedAt: s.deps.Now().UTC().Format(time.RFC3339),
	}
	var unavailable *feedReadError
	switch {
	case err == nil:
		status.Result = "current"
	case errors.Is(err, errFeedCheckHandedOff):
		status.Result, status.Detail = "installing", "an update was handed to the helper"
	case errors.Is(err, errFeedCheckDeferred):
		status.Result, status.Detail = "deferred", err.Error()
	case errors.As(err, &unavailable):
		status.Result, status.Detail = "feed-unreachable", err.Error()
	default:
		status.Result, status.Detail = "failed", err.Error()
	}
	s.mu.Lock()
	s.check.FeedCheckStatus = status
	s.mu.Unlock()
	if werr := writeFeedCheckFile(s.deps.Paths.Updates, status); werr != nil && ctx.Err() == nil {
		log.Warnf("Record the feed check: %v", werr)
	}
}

func writeFeedCheckFile(dir string, status FeedCheckStatus) error {
	data, err := json.MarshalIndent(status, "", "  ")
	if err != nil {
		return err
	}
	if err := os.MkdirAll(dir, 0o755); err != nil {
		return err
	}
	tmp := filepath.Join(dir, feedCheckStatusFile+".tmp")
	if err := os.WriteFile(tmp, append(data, '\n'), 0o644); err != nil {
		return err
	}
	return os.Rename(tmp, filepath.Join(dir, feedCheckStatusFile))
}

func readFeedCheckFile(dir string) (*FeedCheckStatus, error) {
	data, err := os.ReadFile(filepath.Join(dir, feedCheckStatusFile))
	if err != nil {
		return nil, err
	}
	var status FeedCheckStatus
	if err := json.Unmarshal(data, &status); err != nil {
		return nil, err
	}
	return &status, nil
}
