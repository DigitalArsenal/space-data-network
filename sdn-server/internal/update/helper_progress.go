package update

import (
	"encoding/json"
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"strings"
	"time"
)

// HelperProgressSchema identifies updates/helper/progress.json.
const HelperProgressSchema = "org.spacedatanetwork.update.helper-progress.v1"

const helperProgressFileName = "progress.json"

// HelperProgress is the heartbeat written by the running self-upgrade helper
// so the daemon's hand-off watchdog can tell a slow-but-working helper (e.g.
// extracting/preparing or waiting for stop under heavy load) from a helper
// that died or wedged without taking over.
type HelperProgress struct {
	Schema    string    `json:"schema"`
	UpdateID  string    `json:"update_id"`
	PID       int       `json:"pid"`
	Phase     string    `json:"phase"`
	StartedAt time.Time `json:"started_at"`
	UpdatedAt time.Time `json:"updated_at"`
}

func helperProgressPath(paths Paths) string {
	return filepath.Join(paths.Updates, "helper", helperProgressFileName)
}

// WriteHelperProgress atomically records the helper's current phase and
// timestamp under updates/helper/progress.json.
func WriteHelperProgress(paths Paths, p HelperProgress) error {
	if strings.TrimSpace(paths.Updates) == "" || strings.TrimSpace(p.UpdateID) == "" || p.PID <= 0 {
		return errors.New("invalid helper progress record")
	}
	p.Schema = HelperProgressSchema
	if p.UpdatedAt.IsZero() {
		p.UpdatedAt = time.Now().UTC()
	} else {
		p.UpdatedAt = p.UpdatedAt.UTC()
	}
	if p.StartedAt.IsZero() {
		p.StartedAt = p.UpdatedAt
	} else {
		p.StartedAt = p.StartedAt.UTC()
	}
	dir := filepath.Dir(helperProgressPath(paths))
	if err := os.MkdirAll(dir, 0o755); err != nil {
		return err
	}
	return writeJSONAtomic(helperProgressPath(paths), &p)
}

// LoadHelperProgress reads updates/helper/progress.json, returning (nil, nil)
// when no progress record exists.
func LoadHelperProgress(paths Paths) (*HelperProgress, error) {
	data, err := os.ReadFile(helperProgressPath(paths))
	if errors.Is(err, os.ErrNotExist) {
		return nil, nil
	}
	if err != nil {
		return nil, fmt.Errorf("read helper progress: %w", err)
	}
	var p HelperProgress
	if err := json.Unmarshal(data, &p); err != nil {
		return nil, fmt.Errorf("parse helper progress: %w", err)
	}
	if p.Schema != HelperProgressSchema || strings.TrimSpace(p.UpdateID) == "" || p.PID <= 0 || p.UpdatedAt.IsZero() {
		return nil, fmt.Errorf("invalid helper progress record %s", helperProgressPath(paths))
	}
	return &p, nil
}

// ClearHelperProgress removes updates/helper/progress.json when updateID is
// empty or matches the recorded update_id.
func ClearHelperProgress(paths Paths, updateID string) error {
	path := helperProgressPath(paths)
	if strings.TrimSpace(updateID) != "" {
		existing, err := LoadHelperProgress(paths)
		if err == nil && existing != nil && existing.UpdateID != updateID {
			return nil
		}
	}
	err := os.Remove(path)
	if errors.Is(err, os.ErrNotExist) {
		return nil
	}
	return err
}

// ProcessRunning reports whether pid refers to a live (non-zombie) process.
func ProcessRunning(pid int) bool {
	return processRunning(pid)
}
