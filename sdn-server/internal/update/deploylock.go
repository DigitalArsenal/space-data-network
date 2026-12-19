package update

import (
	"context"
	"crypto/rand"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"strings"
	"time"
)

// THE DEPLOY LOCK, TAKEN BY THE UPDATE LANE (stack #3078).
//
// /run/sdn-deploy.lock is the box's advisory cutover lock: one line,
// `holder=<h> issue=<n> action=<a>`, taken by whoever is about to change the
// box. Until now the update lane only READ it (deployledger.go), so a
// feed-check install could land in the middle of another deploy. The lane now
// takes it the way an operator does: it waits for it (bounded), writes
// ACQUIRE and RELEASE ledger lines around the roll, and the helper that
// finishes the swap releases it after the health gate.
//
// The lock is advisory and never broken by force: a lock this lane did not
// write is waited for and never removed. The lock FILE is the operator's one
// line, so it can be read, and mirrored into the ledger, by anyone. What makes
// it this lane's is a private sidecar (<lock>.lane, mode 0600) holding a token
// and the pid of the process that holds the lock; the helper presents the token
// to take the lock over. A sidecar whose pid is gone (a helper killed mid-roll)
// makes the lock stale, and it may be taken over, with a ledger line saying so.

const (
	// DeployLockEnv names a lock file in place of the default. It exists for
	// boxes without a writable /run (a Mac, a home bundle) and for throwaway
	// nodes that must not touch a real box's lock.
	DeployLockEnv = "SDN_DEPLOY_LOCK"
	// DeployLedgerEnv names the operator mirror ledger in place of
	// SystemDeployLedger, for the same boxes.
	DeployLedgerEnv = "SDN_DEPLOY_LEDGER"

	// DeployLockIssue is the stack issue every lane-taken lock names.
	DeployLockIssue = "3078"

	defaultLockPath = "/run/sdn-deploy.lock"
	laneSuffix      = ".lane"
	lockPoll        = 2 * time.Second
	// A lock this lane wrote whose pid is gone is stale only after this long,
	// so the helper that adopts the lock (rewrites the pid) never races a
	// waiter that read the daemon's pid just after the daemon exited.
	staleLockAfter = 30 * time.Second
)

// ErrDeployLockBusy is returned when another deploy held the lock for the whole
// wait. The caller retries at its next check.
var ErrDeployLockBusy = errors.New("the deploy lock is held by another deploy")

// DeployLockPath is the lock this bundle's box uses: $SDN_DEPLOY_LOCK, else
// /run/sdn-deploy.lock where /run is writable, else deploy.lock beside the
// bundle's updates.
func (p Paths) DeployLockPath() string {
	if v := strings.TrimSpace(os.Getenv(DeployLockEnv)); v != "" {
		return v
	}
	if info, err := os.Stat(filepath.Dir(defaultLockPath)); err == nil && info.IsDir() && dirWritable(filepath.Dir(defaultLockPath)) {
		return defaultLockPath
	}
	if _, err := os.Stat(defaultLockPath); err == nil {
		return defaultLockPath // present but not ours to create: still the box's lock
	}
	return filepath.Join(p.Updates, "deploy.lock")
}

// SystemLedgerPath is the operator mirror ledger.
func (p Paths) SystemLedgerPath() string {
	if v := strings.TrimSpace(os.Getenv(DeployLedgerEnv)); v != "" {
		return v
	}
	return SystemDeployLedger
}

// DeployLock is a lock this process holds or has adopted.
type DeployLock struct {
	paths Paths
	token string
	// Holder is the name written into the lock's holder= field.
	Holder string
	// entry carries the ledger fields of the roll the lock covers.
	entry DeployLedgerEntry
}

// DeployLockRequest says who takes the lock and for which roll.
type DeployLockRequest struct {
	// Holder is the lock's holder= value: the trigger ("feed-check", "signal").
	Holder   string
	UpdateID string
	Version  string
	Sequence int64
	Channel  string
	// Wait bounds how long a held lock is waited for.
	Wait time.Duration
	// Poll is the wait between looks; zero uses two seconds.
	Poll time.Duration
}

// laneRecord is the sidecar: who holds the lock this lane took.
type laneRecord struct {
	Token string `json:"token"`
	PID   int    `json:"pid"`
	// Line is the lock file's content this lane wrote.
	Line string `json:"line"`
}

func readLane(path string) (*laneRecord, error) {
	raw, err := os.ReadFile(path + laneSuffix)
	if err != nil {
		return nil, err
	}
	var rec laneRecord
	if err := json.Unmarshal(raw, &rec); err != nil {
		return nil, err
	}
	return &rec, nil
}

func writeLane(path string, rec laneRecord) error {
	raw, err := json.Marshal(rec)
	if err != nil {
		return err
	}
	tmp := path + laneSuffix + ".tmp"
	if err := os.WriteFile(tmp, raw, 0o600); err != nil {
		return err
	}
	return os.Rename(tmp, path+laneSuffix)
}

func newLockToken() (string, error) {
	var b [12]byte
	if _, err := rand.Read(b[:]); err != nil {
		return "", err
	}
	return hex.EncodeToString(b[:]), nil
}

// AcquireDeployLock takes the lock, waiting for a holder up to req.Wait, and
// records ACQUIRE. It returns ErrDeployLockBusy when the wait ends with the lock
// still held.
func AcquireDeployLock(ctx context.Context, paths Paths, req DeployLockRequest) (*DeployLock, error) {
	token, err := newLockToken()
	if err != nil {
		return nil, err
	}
	if req.Poll <= 0 {
		req.Poll = lockPoll
	}
	path := paths.DeployLockPath()
	if err := os.MkdirAll(filepath.Dir(path), 0o755); err != nil {
		return nil, fmt.Errorf("deploy lock %s: %w", path, err)
	}
	deadline := time.Now().Add(req.Wait)
	logged := false
	for {
		line := fmt.Sprintf("holder=%s issue=%s action=update-%s\n", req.Holder, DeployLockIssue, req.UpdateID)
		f, err := os.OpenFile(path, os.O_WRONLY|os.O_CREATE|os.O_EXCL, 0o644)
		if err == nil {
			_, werr := f.WriteString(line)
			cerr := f.Close()
			if werr != nil || cerr != nil {
				_ = os.Remove(path)
				return nil, fmt.Errorf("deploy lock %s: write: %v %v", path, werr, cerr)
			}
			if lerr := writeLane(path, laneRecord{Token: token, PID: os.Getpid(), Line: line}); lerr != nil {
				_ = os.Remove(path)
				return nil, fmt.Errorf("deploy lock %s: %w", path, lerr)
			}
			lock := &DeployLock{paths: paths, token: token, Holder: req.Holder, entry: DeployLedgerEntry{
				UpdateID: req.UpdateID, Version: req.Version, Sequence: req.Sequence, Channel: req.Channel, Trigger: req.Holder,
			}}
			entry := lock.entry
			entry.Action = "acquire"
			if lerr := RecordDeployLedgerEntry(paths, entry); lerr != nil {
				_ = os.Remove(path)
				_ = os.Remove(path + laneSuffix)
				return nil, lerr
			}
			return lock, nil
		}
		if !errors.Is(err, os.ErrExist) {
			return nil, fmt.Errorf("deploy lock %s: %w", path, err)
		}
		if empty, why := leftoverEmptyLock(path); empty {
			// A released operator lock is left behind as a 0-byte file (the box's
			// own procedure clears it as stale before the next take): no holder,
			// no flock, nothing to wait for.
			if rerr := os.Remove(path); rerr == nil {
				_ = RecordDeployLedgerEntry(paths, DeployLedgerEntry{Action: "lock-stale-removed", UpdateID: req.UpdateID, Trigger: req.Holder, Reason: why})
			}
			continue
		}
		if stale, why := staleLaneLock(path); stale {
			// Take it over by replacing the dead lane's file; two waiters
			// racing here both remove, and only one O_EXCL create wins.
			if rerr := os.Remove(path); rerr == nil {
				_ = os.Remove(path + laneSuffix)
				_ = RecordDeployLedgerEntry(paths, DeployLedgerEntry{Action: "lock-stale-removed", UpdateID: req.UpdateID, Trigger: req.Holder, Reason: why})
			}
			continue
		}
		if !logged {
			logged = true
			holder, _ := os.ReadFile(path)
			log.Infof("Deploy lock %s is held (%s); waiting up to %s before update %s.", path, strings.TrimSpace(string(holder)), req.Wait, req.UpdateID)
		}
		if !time.Now().Before(deadline) {
			return nil, fmt.Errorf("%w (%s)", ErrDeployLockBusy, path)
		}
		select {
		case <-ctx.Done():
			return nil, ctx.Err()
		case <-time.After(req.Poll):
		}
	}
}

// leftoverEmptyLock reports a 0-byte lock file that no process holds an flock
// on: what a released lock leaves behind, with the evidence an operator checks
// (no holder written, flock free) before clearing it.
func leftoverEmptyLock(path string) (bool, string) {
	info, err := os.Stat(path)
	if err != nil || info.Size() != 0 || !flockFree(path) {
		return false, ""
	}
	return true, fmt.Sprintf("leftover lock %s: 0 bytes (no holder written), flock free, age %s", path, time.Since(info.ModTime()).Round(time.Second))
}

// staleLaneLock reports a lock this lane wrote whose process is gone.
func staleLaneLock(path string) (bool, string) {
	rec, err := readLane(path)
	if err != nil || rec.PID <= 0 || processRunning(rec.PID) {
		return false, ""
	}
	info, err := os.Stat(path + laneSuffix)
	if err != nil || time.Since(info.ModTime()) < staleLockAfter {
		return false, ""
	}
	body, err := os.ReadFile(path)
	if err != nil || string(body) != rec.Line {
		return false, "" // the lock is not the one this record names
	}
	return true, fmt.Sprintf("lock %q written by the update lane; its pid %d is gone", strings.TrimSpace(string(body)), rec.PID)
}

// Token is the secret the helper presents to take over the lock.
func (l *DeployLock) Token() string {
	if l == nil {
		return ""
	}
	return l.token
}

// AdoptDeployLock lets the helper that finishes a roll take over the lock its
// daemon took: it rewrites the pid, so the lock lives while the helper does.
// Adoption fails when the lock is not the one the token names.
func AdoptDeployLock(paths Paths, token string, entry DeployLedgerEntry) (*DeployLock, error) {
	token = strings.TrimSpace(token)
	if token == "" {
		return nil, errors.New("no deploy lock token")
	}
	path := paths.DeployLockPath()
	rec, err := readLane(path)
	if err != nil || rec.Token != token {
		body, _ := os.ReadFile(path)
		return nil, fmt.Errorf("adopt deploy lock %s: held by %q, not by this roll", path, strings.TrimSpace(string(body)))
	}
	if body, err := os.ReadFile(path); err != nil || string(body) != rec.Line {
		return nil, fmt.Errorf("adopt deploy lock %s: the lock is no longer the one this roll took", path)
	}
	rec.PID = os.Getpid()
	if err := writeLane(path, *rec); err != nil {
		return nil, err
	}
	return &DeployLock{paths: paths, token: token, Holder: strings.TrimPrefix(strings.Fields(rec.Line)[0], "holder="), entry: entry}, nil
}

// SetRoll names the release the lock covers, for the RELEASE line.
func (l *DeployLock) SetRoll(version string, sequence int64, channel string) {
	if l == nil {
		return
	}
	l.entry.Version, l.entry.Sequence, l.entry.Channel = version, sequence, channel
}

// Release records RELEASE and removes the lock, only if it is still this
// roll's. It is safe to call twice and on a nil lock.
func (l *DeployLock) Release(reason string) {
	if l == nil || l.token == "" {
		return
	}
	path := l.paths.DeployLockPath()
	rec, err := readLane(path)
	if err != nil || rec.Token != l.token {
		l.token = ""
		return
	}
	entry := l.entry
	entry.Action = "release"
	entry.Reason = reason
	if entry.Trigger == "" {
		entry.Trigger = l.Holder
	}
	// Written while the lock is still held, so the line names its holder.
	if err := RecordDeployLedgerEntry(l.paths, entry); err != nil {
		log.Warnf("Deploy lock release not recorded: %v", err)
	}
	if body, err := os.ReadFile(path); err == nil && string(body) == rec.Line {
		if err := os.Remove(path); err != nil && !errors.Is(err, os.ErrNotExist) {
			log.Warnf("Deploy lock %s not removed: %v", path, err)
		}
	}
	_ = os.Remove(path + laneSuffix)
	l.token = ""
}
