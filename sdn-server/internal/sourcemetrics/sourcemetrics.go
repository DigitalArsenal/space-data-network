// Package sourcemetrics is the node's OPERATIONAL ledger for data-source
// retrieval: what the host's own connectors did, when, and how much they moved.
//
// BOUNDARY. This package records connector facts ONLY — an outbound HTTP fetch
// completed with status S and N bytes; a provenance-tagged ingest batch B landed
// for source X. It never parses a payload, never decides what to fetch, never
// schedules anything. Those decisions live in the wasm ingest flows
// (space-data-network-modules flows/celestrak-*-ingest). The host contributes
// timers, egress, guarded persistence — and this bookkeeping of its own I/O.
//
// SEPARATE DATABASE. Operational metrics live in their own sqlite file
// (source-metrics.db) beside the record store, never inside it — the same
// safety pattern as auth.db / audit.db / storefront.db. A record-store rebuild
// must not take the operator's retrieval history with it, and metric writes
// must never contend with the single-writer standards store.
//
// SOURCE ID. Rows are keyed by "<provider_id>/<source_name>" — the exact
// provenance pair the wasm parser stamps onto every record through
// storage.ingest_with_source. That makes the ledger joinable to the records it
// describes (storage.SourceTags) and to their publications
// (storage.DatasetShardPublication) without inventing a second identity space.
package sourcemetrics

import (
	"context"
	"database/sql"
	"errors"
	"fmt"
	"path/filepath"
	"strings"
	"sync"
	"time"

	logging "github.com/ipfs/go-log/v2"

	"github.com/spacedatanetwork/sdn-server/internal/flatsqldrv"
	"github.com/spacedatanetwork/sdn-server/internal/ops"
)

var log = logging.Logger("sourcemetrics")

// DBFileName is the operational metrics database, opened beside the record
// store directory (never inside it).
const DBFileName = "source-metrics.db"

// DefaultDebounceHours is the retrieval debounce the CelesTrak fetch policy
// binds this node to: the same published payload is not re-pulled inside a 3 h
// window. It is reported per source so an operator (and the $APPS widget) can
// see the window the node is actually honoring.
const DefaultDebounceHours = 3.0

// SourceID composes the ledger key from the provenance pair the wasm parser
// stamps on every record. Empty components are tolerated so a malformed ingest
// still records SOMETHING rather than being silently dropped.
func SourceID(providerID, sourceName string) string {
	providerID = strings.TrimSpace(providerID)
	sourceName = strings.TrimSpace(sourceName)
	switch {
	case providerID == "" && sourceName == "":
		return ""
	case providerID == "":
		return sourceName
	case sourceName == "":
		return providerID
	}
	return providerID + "/" + sourceName
}

// Fetch is one completed outbound retrieval attempt, as observed by the host's
// HTTP egress connector. The connector knows the URL, not the source — sources
// are attributed later, when the ingest cap reports the same source_url.
type Fetch struct {
	URL        string
	Status     int
	Bytes      int64
	DurationMs int64
	Err        string
	At         time.Time
	// ETag / LastModified are the response validators a 2xx carried. They
	// are stored only on a 2xx, so a 304 or a failure never blanks the
	// validators the next request must present.
	ETag         string
	LastModified string
}

// Ingest is one provenance-tagged batch that reached the store through
// storage.ingest_with_source.
type Ingest struct {
	// AppID is the module/flow instance that drove the ingest. It attributes a
	// source to a running app without the host having to know what the app is
	// for.
	AppID      string
	ProviderID string
	SourceName string
	SourceURL  string
	Schema     string
	BatchID    string
	// PullBytes is the size of the RETRIEVED payload (the raw archive segment
	// the parser hands back), not the size of the normalized records.
	PullBytes int64
	Records   int
	Inserted  int
	At        time.Time
	// OriginID / OriginName / DatasetID name the upstream ORGANIZATION and
	// dataset the module declared for the batch (ingest meta origin_id /
	// origin_name / dataset_id). Written when non-empty, never blanked.
	OriginID   string
	OriginName string
	DatasetID  string
}

// PNM is the latest publication notification observed for a source.
type PNM struct {
	ID          string
	CID         string
	Schema      string
	FeedHead    string
	RecordCount int
	PublishedAt time.Time
}

// Source is one ledger row: the $APPS retrieval feed for a single data source.
type Source struct {
	SourceID   string `json:"source_id"`
	AppID      string `json:"app_id,omitempty"`
	ProviderID string `json:"provider_id"`
	SourceName string `json:"source_name"`
	SourceURL  string `json:"source_url,omitempty"`

	// Retrieved-not-derived. Every row this package writes describes a payload
	// this node PULLED from a publisher; nothing here is a fit, a propagation,
	// or any other derived product.
	Origin string `json:"origin"`

	LastRetrievedAt   *time.Time `json:"-"`
	DebounceHours     float64    `json:"debounce_hours"`
	LastPullSizeBytes int64      `json:"last_pull_size_bytes"`

	LastStatus     int    `json:"last_status,omitempty"`
	LastError      string `json:"last_error,omitempty"`
	LastDurationMs int64  `json:"last_duration_ms,omitempty"`

	LastBatchID string `json:"last_batch_id,omitempty"`
	// LastBatchRepeated is true when the most recent pull carried the SAME
	// content hash as the previous one — the source republished nothing. This
	// is the honest "debounce hit" signal: the fetch happened, the data did not
	// change, and the store deduplicated it.
	LastBatchRepeated bool `json:"last_batch_repeated"`

	// LastSchemas / LastRecords / LastInserted describe the LAST PULL as a
	// whole, summed across every schema that one retrieved payload produced.
	LastSchemas  []string `json:"last_schemas,omitempty"`
	LastRecords  int      `json:"last_records,omitempty"`
	LastInserted int      `json:"last_inserted,omitempty"`

	// Invalidated is set when boot reconciliation found this row claiming
	// records the record store does not hold. The row is kept (source_url,
	// app_id and the fetch counter are still true) but its SUCCESS claim is
	// withdrawn, so the source reads as never-successfully-ingested.
	Invalidated       bool       `json:"invalidated,omitempty"`
	InvalidatedAt     *time.Time `json:"invalidated_at,omitempty"`
	InvalidatedReason string     `json:"invalidated_reason,omitempty"`

	FetchCount  int64 `json:"fetch_count"`
	IngestCount int64 `json:"ingest_count"`

	// OriginID / OriginName / DatasetID are the upstream organization and
	// dataset the ingest module declared for this lane (empty when it never
	// did; the $ICN resolver then falls back to config and the registry).
	OriginID   string `json:"origin_id,omitempty"`
	OriginName string `json:"origin_name,omitempty"`
	DatasetID  string `json:"dataset_id,omitempty"`

	LastPNM *PNM `json:"-"`
}

// Store is the operational metrics database handle. All methods are safe for
// concurrent use and NEVER return an error to their connector callers — a
// bookkeeping failure must not fail a retrieval. Failures are logged.
type Store struct {
	db     *sql.DB
	closer func() error

	mu sync.Mutex
	// now is injectable for tests.
	now func() time.Time
	// alerts is the node's operational alert registry, handed in by the node
	// via SetAlerts. Nil until then, and every use tolerates nil: the ledger
	// is the durable record, the registry is only how a CURRENT failure stays
	// visible to an operator.
	alerts ops.Sink
	// seq and lastFailure* order overlapping attempts of a multi-timer flow
	// (stack issue 1018) so a clean run of one timer clears only failures
	// recorded before that attempt started.
	seq            uint64
	lastFailureAt  map[string]time.Time
	lastFailureSeq map[string]uint64
}

// AttemptStamp identifies when a flow attempt was admitted by RecordAttempt.
// Passing it to an attempt's outcome keeps a sibling timer's clean finish from
// clearing a failure recorded after this attempt began.
type AttemptStamp struct {
	At  time.Time
	Seq uint64
}

// Lane alert thresholds. A single failed retrieval is ordinary — a publisher
// returning 304, a window not yet due — so nothing is raised for it. Two in a
// row means the lane is not recovering on its own; four means it has burned
// through the escalating backoff and is not coming back without a human.
const (
	LaneFailingWarningThreshold = 2
	LaneFailingErrorThreshold   = 4
)

// SetAlerts hands this ledger the node's alert registry so a failing retrieval
// lane surfaces on the operator probes instead of only in the logs. Safe to
// call with a nil registry; safe to call before or after any recording.
func (s *Store) SetAlerts(sink ops.Sink) {
	if s == nil {
		return
	}
	s.mu.Lock()
	defer s.mu.Unlock()
	s.alerts = sink
}

// laneSeverity maps a failure streak onto an alert severity, or "" when the
// streak is too short to be worth an operator's attention.
func laneSeverity(consecutiveFailures int) string {
	switch {
	case consecutiveFailures >= LaneFailingErrorThreshold:
		return ops.SeverityError
	case consecutiveFailures >= LaneFailingWarningThreshold:
		return ops.SeverityWarning
	}
	return ""
}

// raiseLaneAlertLocked reports a failing retrieval lane. Caller holds s.mu.
func (s *Store) raiseLaneAlertLocked(appID string, consecutiveFailures int, reason string) {
	if s.alerts == nil {
		return
	}
	severity := laneSeverity(consecutiveFailures)
	if severity == "" {
		return
	}
	s.alerts.Raise(ops.KindLaneFailing, appID, severity, reason)
}

// SeedLaneAlerts rebuilds the lane_failing alerts from the durable ledger, so a
// daemon restart does not hide a lane that has been failing for days. Called
// once at node start, right after SetAlerts.
//
// Restart amnesia is exactly how the 2026-09 outage stayed invisible: the
// counters were in app_attempts the whole time and nothing read them back.
func (s *Store) SeedLaneAlerts() int {
	if s == nil || s.db == nil {
		return 0
	}
	s.mu.Lock()
	defer s.mu.Unlock()
	if s.alerts == nil {
		return 0
	}
	rows, err := s.db.Query(
		`SELECT app_id, consecutive_failures, last_failure_reason
		   FROM app_attempts
		  WHERE consecutive_failures >= ?
		  ORDER BY app_id`, LaneFailingWarningThreshold)
	if err != nil {
		log.Debugf("seed lane alerts: %v", err)
		return 0
	}
	defer rows.Close()
	seeded := 0
	for rows.Next() {
		var (
			appID    string
			failures int
			reason   string
		)
		if err := rows.Scan(&appID, &failures, &reason); err != nil {
			log.Debugf("seed lane alerts: %v", err)
			continue
		}
		appID = strings.TrimSpace(appID)
		if appID == "" {
			continue
		}
		if strings.TrimSpace(reason) == "" {
			reason = "failing since before this daemon started"
		}
		s.raiseLaneAlertLocked(appID, failures, reason)
		seeded++
	}
	if seeded > 0 {
		log.Warnf("Seeded %d failing retrieval lane(s) from the ledger; a restart does not clear a lane that is still down", seeded)
	}
	return seeded
}

// Open creates or opens the operational metrics database beside the record
// store directory. storeDir is the directory holding the record store (the
// caller passes filepath.Dir(store.Path())).
func Open(storeDir string) (*Store, error) {
	if strings.TrimSpace(storeDir) == "" {
		return nil, errors.New("sourcemetrics: store directory is required")
	}
	path := filepath.Join(storeDir, DBFileName)
	db, closer, err := flatsqldrv.OpenStandalone(path)
	if err != nil {
		return nil, fmt.Errorf("sourcemetrics: open %s: %w", path, err)
	}
	s := &Store{db: db, closer: closer, now: time.Now}
	if err := s.initTables(); err != nil {
		closer()
		return nil, err
	}
	return s, nil
}

// Close releases the database handle.
func (s *Store) Close() error {
	if s == nil || s.closer == nil {
		return nil
	}
	return s.closer()
}

func (s *Store) initTables() error {
	if _, err := s.db.Exec(`
		CREATE TABLE IF NOT EXISTS source_metrics (
			source_id            TEXT PRIMARY KEY,
			app_id               TEXT NOT NULL DEFAULT '',
			provider_id          TEXT NOT NULL DEFAULT '',
			source_name          TEXT NOT NULL DEFAULT '',
			source_url           TEXT NOT NULL DEFAULT '',
			last_retrieved_at    INTEGER NOT NULL DEFAULT 0,
			debounce_hours       REAL    NOT NULL DEFAULT 0,
			last_pull_size_bytes INTEGER NOT NULL DEFAULT 0,
			last_status          INTEGER NOT NULL DEFAULT 0,
			last_error           TEXT    NOT NULL DEFAULT '',
			last_duration_ms     INTEGER NOT NULL DEFAULT 0,
			last_batch_id        TEXT    NOT NULL DEFAULT '',
			last_batch_repeated  INTEGER NOT NULL DEFAULT 0,
			-- last_fetch_seq is the fetch counter for this source's URL at the
			-- moment of the last ingest. It is what separates "a new pull" from
			-- "the same pull delivering a second schema": one GP payload lands
			-- as both OMM and MPE under ONE batch id, and that must not be
			-- mistaken for the publisher republishing identical content.
			last_fetch_seq       INTEGER NOT NULL DEFAULT 0,
			-- last_schemas is every schema the LAST PULL produced, comma
			-- separated. One payload commonly lands as several schemas (a GP
			-- catalog becomes both OMM and MPE), and reporting only the last
			-- one made a 500-record pull look like a 2-record pull.
			last_schemas         TEXT    NOT NULL DEFAULT '',
			last_records         INTEGER NOT NULL DEFAULT 0,
			last_inserted        INTEGER NOT NULL DEFAULT 0,
			fetch_count          INTEGER NOT NULL DEFAULT 0,
			ingest_count         INTEGER NOT NULL DEFAULT 0,
			last_pnm_id          TEXT    NOT NULL DEFAULT '',
			last_pnm_cid         TEXT    NOT NULL DEFAULT '',
			last_pnm_schema      TEXT    NOT NULL DEFAULT '',
			last_pnm_feed_head   TEXT    NOT NULL DEFAULT '',
			last_pnm_records     INTEGER NOT NULL DEFAULT 0,
			last_pnm_at          INTEGER NOT NULL DEFAULT 0,
			updated_at           INTEGER NOT NULL DEFAULT 0
		)`); err != nil {
		return fmt.Errorf("sourcemetrics: create source_metrics: %w", err)
	}

	// Fetch events are keyed by URL because that is ALL the HTTP egress
	// connector knows. RecordIngest joins them to a source by source_url.
	if _, err := s.db.Exec(`
		CREATE TABLE IF NOT EXISTS fetch_events (
			url              TEXT PRIMARY KEY,
			last_status      INTEGER NOT NULL DEFAULT 0,
			last_bytes       INTEGER NOT NULL DEFAULT 0,
			last_duration_ms INTEGER NOT NULL DEFAULT 0,
			last_error       TEXT    NOT NULL DEFAULT '',
			last_at          INTEGER NOT NULL DEFAULT 0,
			fetch_count      INTEGER NOT NULL DEFAULT 0
		)`); err != nil {
		return fmt.Errorf("sourcemetrics: create fetch_events: %w", err)
	}
	if _, err := s.db.Exec(
		`CREATE INDEX IF NOT EXISTS idx_source_metrics_retrieved ON source_metrics(last_retrieved_at DESC)`); err != nil {
		return fmt.Errorf("sourcemetrics: create source_metrics index: %w", err)
	}

	// Attempt log, keyed by APP. A source row only exists once an ingest has
	// SUCCEEDED, so a flow whose pulls keep failing has no row at all and reads
	// as "never retrieved" — which made it due on every single restart and
	// turned a restart loop into a retry storm against an endpoint that was
	// already refusing us. Observed live: a 403'd CelesTrak endpoint re-hit on
	// boot. What a publisher is owed is a limit on ATTEMPTS, not on successes.
	if _, err := s.db.Exec(`
		CREATE TABLE IF NOT EXISTS app_attempts (
			app_id          TEXT PRIMARY KEY,
			last_attempt_at INTEGER NOT NULL DEFAULT 0,
			attempt_count   INTEGER NOT NULL DEFAULT 0,
			-- consecutive_failures counts attempts since the last SUCCESSFUL
			-- ingest. It drives an escalating backoff: a publisher that has
			-- started refusing us is telling us to ask less often, and retrying
			-- a refusing endpoint on the same cadence forever is how a node
			-- earns a longer ban rather than a shorter one.
			consecutive_failures INTEGER NOT NULL DEFAULT 0
		)`); err != nil {
		return fmt.Errorf("sourcemetrics: create app_attempts: %w", err)
	}
	// CREATE TABLE IF NOT EXISTS adds nothing to a table that already exists, so
	// a column introduced later never reaches a deployed node — the ledger keeps
	// its original shape and the feature that needs the column is silently inert.
	// That is exactly what happened to the escalating backoff: it shipped, and on
	// every existing host AttemptState's SELECT failed, reported "never
	// attempted", and disabled the very debounce it was meant to widen.
	if err := s.ensureAppAttemptsColumns(); err != nil {
		return err
	}
	if err := s.ensureSourceMetricsColumns(); err != nil {
		return err
	}
	if err := s.ensureFetchEventsColumns(); err != nil {
		return err
	}
	return nil
}

// ensureSourceMetricsColumns adds columns the current build expects but an
// older ledger does not have — same additive-only contract as
// ensureAppAttemptsColumns, and for the same reason: CREATE TABLE IF NOT EXISTS
// adds nothing to a table that already exists, so a column introduced later
// never reaches a deployed node.
func (s *Store) ensureSourceMetricsColumns() error {
	existing, err := s.columnSet("source_metrics")
	if err != nil {
		return err
	}
	for _, col := range []struct{ name, ddl string }{
		{"invalidated_at", `ALTER TABLE source_metrics ADD COLUMN invalidated_at INTEGER NOT NULL DEFAULT 0`},
		{"invalidated_reason", `ALTER TABLE source_metrics ADD COLUMN invalidated_reason TEXT NOT NULL DEFAULT ''`},
		// Origin columns ($ICN provenance): the organization and dataset the
		// ingest module declared for the lane.
		{"origin_id", `ALTER TABLE source_metrics ADD COLUMN origin_id TEXT NOT NULL DEFAULT ''`},
		{"origin_name", `ALTER TABLE source_metrics ADD COLUMN origin_name TEXT NOT NULL DEFAULT ''`},
		{"dataset_id", `ALTER TABLE source_metrics ADD COLUMN dataset_id TEXT NOT NULL DEFAULT ''`},
	} {
		if existing[col.name] {
			continue
		}
		if _, err := s.db.Exec(col.ddl); err != nil {
			return fmt.Errorf("sourcemetrics: add source_metrics.%s: %w", col.name, err)
		}
	}
	return nil
}

// ensureFetchEventsColumns adds the response-validator columns to an existing
// fetch_events table. Additive only, same contract as the other ensure*
// helpers: a node upgraded in place keeps its retrieval history and gains the
// ETag / Last-Modified gating the CelesTrak fetch policy asks for.
func (s *Store) ensureFetchEventsColumns() error {
	existing, err := s.columnSet("fetch_events")
	if err != nil {
		return err
	}
	for _, col := range []struct{ name, ddl string }{
		{"last_etag", `ALTER TABLE fetch_events ADD COLUMN last_etag TEXT NOT NULL DEFAULT ''`},
		{"last_modified", `ALTER TABLE fetch_events ADD COLUMN last_modified TEXT NOT NULL DEFAULT ''`},
	} {
		if existing[col.name] {
			continue
		}
		if _, err := s.db.Exec(col.ddl); err != nil {
			return fmt.Errorf("sourcemetrics: add fetch_events.%s: %w", col.name, err)
		}
	}
	return nil
}

// columnSet returns the column names of a table.
func (s *Store) columnSet(table string) (map[string]bool, error) {
	existing := map[string]bool{}
	rows, err := s.db.Query(fmt.Sprintf(`PRAGMA table_info(%s)`, table))
	if err != nil {
		return nil, fmt.Errorf("sourcemetrics: inspect %s: %w", table, err)
	}
	defer rows.Close()
	for rows.Next() {
		var (
			cid        int
			name, typ  string
			notNull    int
			defaultVal sql.NullString
			pk         int
		)
		if err := rows.Scan(&cid, &name, &typ, &notNull, &defaultVal, &pk); err != nil {
			return nil, fmt.Errorf("sourcemetrics: scan %s columns: %w", table, err)
		}
		existing[name] = true
	}
	if err := rows.Err(); err != nil {
		return nil, fmt.Errorf("sourcemetrics: iterate %s columns: %w", table, err)
	}
	return existing, nil
}

// ensureAppAttemptsColumns adds columns the current build expects but an older
// ledger does not have. Additive only: it never drops or rewrites a column, so
// a rollback to the previous binary still reads the table fine.
func (s *Store) ensureAppAttemptsColumns() error {
	existing, err := s.columnSet("app_attempts")
	if err != nil {
		return err
	}

	if !existing["consecutive_failures"] {
		if _, err := s.db.Exec(
			`ALTER TABLE app_attempts ADD COLUMN consecutive_failures INTEGER NOT NULL DEFAULT 0`); err != nil {
			return fmt.Errorf("sourcemetrics: add app_attempts.consecutive_failures: %w", err)
		}
		log.Infof("sourcemetrics: added app_attempts.consecutive_failures to an existing ledger (escalating backoff was inert without it)")
	}
	// A streak that widens a publisher's window to 12 or 24 hours is an
	// operational decision this node makes about itself, and until now it made
	// it without recording a single reason: the counter said "2 consecutive
	// failures" and nothing anywhere said what failed. A backoff nobody can
	// explain cannot be trusted or cleared on evidence.
	if !existing["last_failure_reason"] {
		if _, err := s.db.Exec(
			`ALTER TABLE app_attempts ADD COLUMN last_failure_reason TEXT NOT NULL DEFAULT ''`); err != nil {
			return fmt.Errorf("sourcemetrics: add app_attempts.last_failure_reason: %w", err)
		}
		log.Infof("sourcemetrics: added app_attempts.last_failure_reason to an existing ledger (a backoff streak had no recorded cause)")
	}
	if !existing["last_failure_at"] {
		if _, err := s.db.Exec(
			`ALTER TABLE app_attempts ADD COLUMN last_failure_at INTEGER NOT NULL DEFAULT 0`); err != nil {
			return fmt.Errorf("sourcemetrics: add app_attempts.last_failure_at: %w", err)
		}
	}
	return nil
}

// MaxDebounceHours caps the escalating backoff. Past a day of refusals the
// problem is not cadence, and a node should still check daily rather than give
// up on a source forever.
const MaxDebounceHours = 24.0

// EffectiveDebounceHours returns the window a source is owed after
// consecutiveFailures failed attempts: the base window doubled per failure,
// capped at MaxDebounceHours.
func EffectiveDebounceHours(consecutiveFailures int) float64 {
	return EffectiveDebounceHoursFrom(DefaultDebounceHours, consecutiveFailures)
}

// EffectiveDebounceHoursFrom is EffectiveDebounceHours from an explicit base
// window, for a lane the operator has given its own cadence
// (config.FlowService.RetrievalInterval).
//
// The ESCALATION is deliberately identical: a configured base only changes
// where the backoff starts, never that a refusing publisher is asked less
// often, and never the MaxDebounceHours ceiling. A non-positive base falls
// back to DefaultDebounceHours rather than removing the gate — "no window"
// is not a value this function will produce.
func EffectiveDebounceHoursFrom(baseHours float64, consecutiveFailures int) float64 {
	hours := baseHours
	if hours <= 0 {
		hours = DefaultDebounceHours
	}
	if hours > MaxDebounceHours {
		return MaxDebounceHours
	}
	for i := 0; i < consecutiveFailures && hours < MaxDebounceHours; i++ {
		hours *= 2
	}
	if hours > MaxDebounceHours {
		hours = MaxDebounceHours
	}
	return hours
}

// RecordAttempt stamps that an app was allowed to start a retrieval, and counts
// it as a failure until an ingest proves otherwise. Assuming failure is the
// safe direction: if the run never lands anything, the window has already
// widened without anyone having to notice.
func (s *Store) RecordAttempt(appID string) AttemptStamp {
	if s == nil || s.db == nil {
		return AttemptStamp{}
	}
	appID = strings.TrimSpace(appID)
	if appID == "" {
		return AttemptStamp{}
	}
	s.mu.Lock()
	defer s.mu.Unlock()
	now := s.now()
	s.seq++
	stamp := AttemptStamp{At: now, Seq: s.seq}
	if _, err := s.db.Exec(`
		INSERT INTO app_attempts (app_id, last_attempt_at, attempt_count, consecutive_failures)
		VALUES (?, ?, 1, 1)
		ON CONFLICT(app_id) DO UPDATE SET
			last_attempt_at      = excluded.last_attempt_at,
			attempt_count        = app_attempts.attempt_count + 1,
			consecutive_failures = app_attempts.consecutive_failures + 1`,
		appID, unixOrZero(now)); err != nil {
		log.Debugf("record attempt %s: %v", appID, err)
	}
	return stamp
}

// clearAppFailuresLocked resets an app's failure streak. Called when a batch
// actually lands, which is the only evidence of success the host has.
func (s *Store) clearAppFailuresLocked(appID string) {
	appID = strings.TrimSpace(appID)
	if appID == "" {
		return
	}
	if _, err := s.db.Exec(
		`UPDATE app_attempts SET consecutive_failures = 0, last_failure_reason = '' WHERE app_id = ?`,
		appID); err != nil {
		log.Debugf("clear failures %s: %v", appID, err)
	}
	delete(s.lastFailureAt, appID)
	delete(s.lastFailureSeq, appID)
	if s.alerts != nil {
		s.alerts.Clear(ops.KindLaneFailing, appID)
	}
}

// RecordAttemptUnchanged closes an attempt whose conditional fetch answered
// 304: the publisher had nothing new, the node holds the current set, and that
// is a success without a batch. The streak RecordAttempt opened is cleared the
// way an ingest clears it, so an unchanged upstream never widens the window
// or raises a lane alert.
func (s *Store) RecordAttemptUnchanged(appID string) {
	s.closeAttemptSucceededAt(appID, "upstream unchanged (304), nothing new to land", AttemptStamp{})
}

// RecordAttemptUnchangedAt closes an attempt stamped at attempt whose
// conditional fetch answered 304.
func (s *Store) RecordAttemptUnchangedAt(appID string, attempt AttemptStamp) {
	s.closeAttemptSucceededAt(appID, "upstream unchanged (304), nothing new to land", attempt)
}

// RecordAttemptSucceeded closes an attempt that succeeded by the run's own
// account, with no batch to show for it because none was owed: a flow that
// declares no storage_ingest capability (record-retention) never lands one,
// so "no batch landed" says nothing about it. The streak is cleared as an
// ingest clears it.
func (s *Store) RecordAttemptSucceeded(appID string) {
	s.closeAttemptSucceededAt(appID, "run succeeded; the flow stores nothing, so no batch was owed", AttemptStamp{})
}

// RecordAttemptSucceededAt closes an attempt stamped at attempt that succeeded
// with no batch owed.
func (s *Store) RecordAttemptSucceededAt(appID string, attempt AttemptStamp) {
	s.closeAttemptSucceededAt(appID, "run succeeded; the flow stores nothing, so no batch was owed", attempt)
}

// RecordAttemptLocalSucceeded closes an attempt of a flow that fetches from no
// publisher and ran without an error, whatever it stored. A catalog builder's
// tick with nothing new to write is normal. The streak is cleared as an ingest
// clears it.
func (s *Store) RecordAttemptLocalSucceeded(appID string) {
	s.closeAttemptSucceededAt(appID, "run succeeded; the flow fetches from no publisher, so nothing new to store is not a failure", AttemptStamp{})
}

// RecordAttemptLocalSucceededAt closes an attempt stamped at attempt of a local
// flow that ran without error, preserving any failure recorded after attempt
// started (stack issue 1018).
func (s *Store) RecordAttemptLocalSucceededAt(appID string, attempt AttemptStamp) {
	s.closeAttemptSucceededAt(appID, "run succeeded; the flow fetches from no publisher, so nothing new to store is not a failure", attempt)
}

func (s *Store) closeAttemptSucceeded(appID, why string) {
	s.closeAttemptSucceededAt(appID, why, AttemptStamp{})
}

func (s *Store) closeAttemptSucceededAt(appID, why string, attempt AttemptStamp) {
	if s == nil || s.db == nil {
		return
	}
	appID = strings.TrimSpace(appID)
	if appID == "" {
		return
	}
	s.mu.Lock()
	defer s.mu.Unlock()
	if !attempt.At.IsZero() {
		var (
			failures int
			reason   string
			failUnix int64
		)
		if err := s.db.QueryRow(
			`SELECT consecutive_failures, last_failure_reason, last_failure_at FROM app_attempts WHERE app_id = ?`,
			appID).Scan(&failures, &reason, &failUnix); err == nil && failures > 0 && strings.TrimSpace(reason) != "" {
			failSeq := s.lastFailureSeq[appID]
			failAt := s.lastFailureAt[appID]
			newerFailure := (attempt.Seq > 0 && failSeq > attempt.Seq) ||
				(!failAt.IsZero() && failAt.After(attempt.At)) ||
				failUnix > unixOrZero(attempt.At)
			if newerFailure {
				// Undo only this clean attempt's pessimistic +1; keep the
				// sibling's recorded failure, backoff, and alert intact.
				if failures > 1 {
					if _, uerr := s.db.Exec(
						`UPDATE app_attempts SET consecutive_failures = consecutive_failures - 1 WHERE app_id = ? AND consecutive_failures > 1`,
						appID); uerr != nil {
						log.Debugf("preserve sibling failure %s: %v", appID, uerr)
					}
				}
				log.Infof("Retrieval attempt for %s: %s (preserving newer failure: %s)", appID, why, reason)
				return
			}
		}
	}
	s.clearAppFailuresLocked(appID)
	log.Infof("Retrieval attempt for %s: %s", appID, why)
}

// noBatchDiagnosisError is implemented by diagnoses that only explain why a
// retrieval attempt landed no batch (such as idle lanes on a multi-lane flow
// or a dead mirror when another mirror landed). When a batch already landed
// and cleared consecutive_failures to 0, such a diagnosis is discarded rather
// than booking a failure and doubling the debounce window (stack #2367).
type noBatchDiagnosisError interface {
	NoBatchDiagnosis() bool
}

func isNoBatchDiagnosis(err error) bool {
	var d noBatchDiagnosisError
	return errors.As(err, &d) && d.NoBatchDiagnosis()
}

func (s *Store) attemptFailures(appID string) (int, bool) {
	if s == nil || s.db == nil {
		return 0, false
	}
	appID = strings.TrimSpace(appID)
	if appID == "" {
		return 0, false
	}
	s.mu.Lock()
	defer s.mu.Unlock()
	var failures int
	if err := s.db.QueryRow(
		`SELECT consecutive_failures FROM app_attempts WHERE app_id = ?`, appID).Scan(&failures); err != nil {
		return 0, false
	}
	return failures, true
}

// AdmitManualRun admits an operator's manual run (dashboard Run now, `apps
// run`). Only the provider's minimum interval holds it back; the failure
// backoff, a penalty for the lane's own failures, does not (RetrievalDue).
//
// Admitted, the attempt is stamped now and finish records how the run ended:
// nil (a clean run) clears the failure streak and with it the backoff the
// operator overrode; an error or a cancellation closes like any attempt
// (RecordAttemptOutcome). Inside the minimum interval finish is nil and
// allowedAt is when the run may start.
func (s *Store) AdmitManualRun(appID string, baseHours float64) (finish func(runErr error), allowedAt time.Time) {
	if due, _, at := s.RetrievalDue(appID, baseHours, false); !due {
		return nil, at
	}
	s.RecordAttempt(appID)
	return func(runErr error) {
		if runErr != nil {
			if isNoBatchDiagnosis(runErr) {
				if failures, ok := s.attemptFailures(appID); ok && failures == 0 {
					s.closeAttemptSucceeded(appID, "manual run succeeded; failure streak and backoff cleared")
					return
				}
			}
			s.RecordAttemptOutcome(appID, runErr)
			return
		}
		s.closeAttemptSucceeded(appID, "manual run succeeded; failure streak and backoff cleared")
	}, time.Time{}
}

// RetrievalDue answers the retrieval gate for one app: whether it may start a
// pull now, why, and, when it may not, when it may. baseHours is the lane's own
// base window (flows.services[].retrieval_interval); 0 keeps the node default
// and each source row's own window. A paged source is not re-asking for the
// same bytes, so the whole-payload default does not describe it.
//
// Two promises are kept. The provider's minimum interval: an attempt inside
// the base window bars another one regardless of how it went, which is what a
// publisher is actually owed (CelesTrak answers a double pull with a 403).
// With backoff set, also the failure backoff: each consecutive failed attempt
// doubles the window (capped), because a publisher that has started refusing
// us is asking to be asked less often, and retrying on the same cadence is how
// a node earns a longer ban instead of a shorter one. Scheduled pulls keep
// both; an operator's manual run only the first.
//
// No ledger means no evidence of a recent pull: allow rather than silently
// stall retrieval on a node whose metrics failed to open.
func (s *Store) RetrievalDue(appID string, baseHours float64, backoff bool) (due bool, reason string, allowedAt time.Time) {
	if s == nil || s.db == nil {
		return true, "retrieval ledger unavailable", time.Time{}
	}
	sources, err := s.Sources()
	if err != nil {
		return true, "retrieval ledger unreadable; treating as never retrieved", time.Time{}
	}
	configured := baseHours > 0
	if !configured {
		baseHours = DefaultDebounceHours
	}
	now := s.now()
	if last, failures := s.AttemptState(appID); last != nil {
		if !backoff {
			failures = 0
		}
		window := hoursDuration(EffectiveDebounceHoursFrom(baseHours, failures))
		if age := now.Sub(*last); age < window {
			allowedAt = last.Add(window)
			if failures > 1 {
				// Name the cause. A widened window whose reason lives nowhere
				// cannot be judged stale, cleared on evidence, or acted on.
				cause := "no cause recorded"
				if recorded := s.AttemptFailureReason(appID); recorded != "" {
					cause = "last: " + recorded
				}
				return false, fmt.Sprintf("last attempt %s ago is inside the %s backoff window (%d consecutive failures; %s)",
					age.Round(time.Second), window, failures, cause), allowedAt
			}
			return false, fmt.Sprintf("last attempt %s ago is inside the %s debounce window",
				age.Round(time.Second), window), allowedAt
		}
	}

	seen := 0
	for _, src := range sources {
		if src.AppID != appID {
			continue
		}
		seen++
		if src.LastRetrievedAt == nil {
			return true, "a source has never been retrieved", time.Time{}
		}
		window := hoursDuration(src.DebounceHours)
		if window <= 0 {
			window = hoursDuration(DefaultDebounceHours)
		}
		// The row stores the node-wide default; a lane the operator gave its
		// own cadence must not be re-gated by it here.
		if configured {
			window = hoursDuration(baseHours)
		}
		if age := now.Sub(*src.LastRetrievedAt); age >= window {
			return true, fmt.Sprintf("source %s last retrieved %s ago (debounce %s)",
				src.SourceID, age.Round(time.Minute), window), time.Time{}
		}
		if at := src.LastRetrievedAt.Add(window); allowedAt.IsZero() || at.Before(allowedAt) {
			allowedAt = at
		}
	}
	if seen == 0 {
		return true, "no source has ever been retrieved by this flow", time.Time{}
	}
	return false, "every source is inside its debounce window", allowedAt
}

// LocalRunDue answers the automatic-run gate for a flow that fetches from no
// publisher, such as a catalog builder over the node's own store. No publisher
// is owed a minimum interval, so neither the base window nor the source rows
// hold it back: its own timer is its cadence. Only its own failures do. After a
// run that ended in an error (a drain error, a node that refused), the next run
// waits the same escalating window a retrieval earns,
// EffectiveDebounceHoursFrom(baseHours, failures), counted from the last
// attempt. An attempt still running has no recorded cause yet, so it does not
// hold back the flow's other timer firing in the same slot.
func (s *Store) LocalRunDue(appID string, baseHours float64) (due bool, reason string, allowedAt time.Time) {
	if s == nil || s.db == nil {
		return true, "retrieval ledger unavailable", time.Time{}
	}
	last, failures := s.AttemptState(appID)
	cause := s.AttemptFailureReason(appID)
	if last == nil || failures == 0 || cause == "" {
		return true, "the flow fetches from no publisher and no failed run stands", time.Time{}
	}
	window := hoursDuration(EffectiveDebounceHoursFrom(baseHours, failures))
	if age := s.now().Sub(*last); age < window {
		return false, fmt.Sprintf("last attempt %s ago is inside the %s backoff window (%d consecutive failures; last: %s)",
			age.Round(time.Second), window, failures, cause), last.Add(window)
	}
	return true, fmt.Sprintf("the %s failure backoff has passed (last: %s)", window, cause), time.Time{}
}

func hoursDuration(hours float64) time.Duration {
	return time.Duration(hours * float64(time.Hour)).Round(time.Millisecond)
}

// RecordAttemptOutcome closes the loop RecordAttempt opens. RecordAttempt
// counts every started retrieval as a failure and an ingest clears it, so a
// streak that is still standing when the run returns is a real failure — and
// its cause was, until this existed, written down nowhere at all. The reason is
// persisted beside the counter and logged at the moment it is earned, because
// the next thing that reads the counter is a 12- or 24-hour window that will
// otherwise look arbitrary.
//
// runErr is the flow's own error, when it had one. A run that returns cleanly
// and still lands nothing is the harder case and the more common one — a
// storage guardrail refusing a batch, a source serving bytes that parse to zero
// records — so it is named explicitly rather than left blank.
func (s *Store) RecordAttemptOutcome(appID string, runErr error) {
	if s == nil || s.db == nil {
		return
	}
	appID = strings.TrimSpace(appID)
	if appID == "" {
		return
	}
	s.mu.Lock()
	defer s.mu.Unlock()

	var failures int
	if err := s.db.QueryRow(
		`SELECT consecutive_failures FROM app_attempts WHERE app_id = ?`, appID).Scan(&failures); err != nil {
		log.Debugf("attempt outcome %s: %v", appID, err)
		return
	}
	if errors.Is(runErr, context.Canceled) {
		if failures == 0 {
			return
		}
		// Undo only this attempt's pessimistic failure. Earlier failures and
		// their diagnosis remain intact. Clear the attempt gate so the next
		// tick can retry after shutdown, instead of waiting another window.
		if _, err := s.db.Exec(`UPDATE app_attempts SET
			consecutive_failures = consecutive_failures - 1, last_attempt_at = 0
			WHERE app_id = ?`, appID); err != nil {
			log.Debugf("cancel attempt %s: %v", appID, err)
		}
		log.Infof("Retrieval attempt for %s: cancelled", appID)
		return
	}
	if failures == 0 && (runErr == nil || isNoBatchDiagnosis(runErr)) {
		// A batch landed and already cleared the streak: nothing to explain.
		// A no-batch diagnosis (e.g. idle lanes on a multi-lane flow or a 502
		// from one mirror when another landed) only explains a standing streak
		// and must never re-fail an attempt after a batch landed (stack #2367).
		return
	}

	now := s.now()
	reason := "run completed but landed no batch"
	if runErr != nil {
		reason = runErr.Error()
		if failures == 0 {
			// A sibling timer cleared the streak before this real error finished
			// (stack issue 1018): record it instead of dropping it.
			failures = 1
		}
	}
	if _, err := s.db.Exec(
		`UPDATE app_attempts SET consecutive_failures = ?, last_failure_reason = ?, last_failure_at = ?, last_attempt_at = CASE WHEN last_attempt_at = 0 THEN ? ELSE last_attempt_at END WHERE app_id = ?`,
		failures, reason, unixOrZero(now), unixOrZero(now), appID); err != nil {
		log.Debugf("record attempt outcome %s: %v", appID, err)
	}
	if s.lastFailureAt == nil {
		s.lastFailureAt = map[string]time.Time{}
		s.lastFailureSeq = map[string]uint64{}
	}
	s.seq++
	s.lastFailureAt[appID] = now
	s.lastFailureSeq[appID] = s.seq
	log.Warnf("Retrieval attempt failed for %s (%d consecutive; next window %.0fh): %s",
		appID, failures, EffectiveDebounceHours(failures), reason)
	s.raiseLaneAlertLocked(appID, failures, reason)
}

// AttemptFailureReason names the cause recorded for an app's current failure
// streak, or "" when there is none.
func (s *Store) AttemptFailureReason(appID string) string {
	if s == nil || s.db == nil {
		return ""
	}
	appID = strings.TrimSpace(appID)
	if appID == "" {
		return ""
	}
	s.mu.Lock()
	defer s.mu.Unlock()
	var reason string
	if err := s.db.QueryRow(
		`SELECT last_failure_reason FROM app_attempts WHERE app_id = ?`, appID).Scan(&reason); err != nil {
		return ""
	}
	return strings.TrimSpace(reason)
}

// AttemptState reports when an app last started a retrieval and how many
// attempts have failed since its last success.
func (s *Store) AttemptState(appID string) (*time.Time, int) {
	if s == nil || s.db == nil {
		return nil, 0
	}
	appID = strings.TrimSpace(appID)
	if appID == "" {
		return nil, 0
	}
	s.mu.Lock()
	defer s.mu.Unlock()
	var (
		at       int64
		failures int
	)
	if err := s.db.QueryRow(
		`SELECT last_attempt_at, consecutive_failures FROM app_attempts WHERE app_id = ?`,
		appID).Scan(&at, &failures); err != nil {
		return nil, 0
	}
	return timeOrNil(at), failures
}

// LastAttempt returns when an app last started a retrieval, or nil if never.
func (s *Store) LastAttempt(appID string) *time.Time {
	if s == nil || s.db == nil {
		return nil
	}
	appID = strings.TrimSpace(appID)
	if appID == "" {
		return nil
	}
	s.mu.Lock()
	defer s.mu.Unlock()
	var at int64
	if err := s.db.QueryRow(
		`SELECT last_attempt_at FROM app_attempts WHERE app_id = ?`, appID).Scan(&at); err != nil {
		return nil
	}
	return timeOrNil(at)
}

func unixOrZero(t time.Time) int64 {
	if t.IsZero() {
		return 0
	}
	return t.UTC().Unix()
}

// appendSchema adds one schema name to a comma-separated list, preserving
// arrival order and never repeating a name.
func appendSchema(list, schema string) string {
	schema = strings.TrimSpace(schema)
	if schema == "" {
		return list
	}
	if list == "" {
		return schema
	}
	for _, existing := range strings.Split(list, ",") {
		if existing == schema {
			return list
		}
	}
	return list + "," + schema
}

// splitSchemas parses the stored comma-separated schema list.
func splitSchemas(list string) []string {
	list = strings.TrimSpace(list)
	if list == "" {
		return nil
	}
	parts := strings.Split(list, ",")
	out := make([]string, 0, len(parts))
	for _, part := range parts {
		if part = strings.TrimSpace(part); part != "" {
			out = append(out, part)
		}
	}
	return out
}

func timeOrNil(unix int64) *time.Time {
	if unix <= 0 {
		return nil
	}
	t := time.Unix(unix, 0).UTC()
	return &t
}

// RecordFetch books one completed outbound retrieval. Called from the module
// HTTP egress connector; never fails the caller.
func (s *Store) RecordFetch(f Fetch) {
	if s == nil || s.db == nil {
		return
	}
	url := strings.TrimSpace(f.URL)
	if url == "" {
		return
	}
	at := f.At
	if at.IsZero() {
		at = s.now()
	}
	s.mu.Lock()
	defer s.mu.Unlock()
	if _, err := s.db.Exec(`
		INSERT INTO fetch_events (url, last_status, last_bytes, last_duration_ms, last_error, last_at, fetch_count)
		VALUES (?, ?, ?, ?, ?, ?, 1)
		ON CONFLICT(url) DO UPDATE SET
			last_status      = excluded.last_status,
			last_bytes       = excluded.last_bytes,
			last_duration_ms = excluded.last_duration_ms,
			last_error       = excluded.last_error,
			last_at          = excluded.last_at,
			fetch_count      = fetch_events.fetch_count + 1`,
		url, f.Status, f.Bytes, f.DurationMs, f.Err, unixOrZero(at)); err != nil {
		log.Debugf("record fetch %s: %v", url, err)
		return
	}
	if f.Status >= 200 && f.Status < 300 && (strings.TrimSpace(f.ETag) != "" || strings.TrimSpace(f.LastModified) != "") {
		s.recordValidatorsLocked(url, f.ETag, f.LastModified)
	}
	// A source already attributed to this URL adopts the fetch immediately, so
	// last_retrieved_at is honest even when the pull carried no new records
	// (304, unchanged payload, or a parse that produced nothing).
	if _, err := s.db.Exec(`
		UPDATE source_metrics SET
			last_retrieved_at = ?,
			last_status       = ?,
			last_error        = ?,
			last_duration_ms  = ?,
			fetch_count       = fetch_count + 1,
			updated_at        = ?
		WHERE source_url = ?`,
		unixOrZero(at), f.Status, f.Err, f.DurationMs, unixOrZero(s.now()), url); err != nil {
		log.Debugf("attribute fetch %s: %v", url, err)
	}
}

// RecordIngest books one provenance-tagged batch that reached the store. This
// is where a URL becomes a SOURCE: the wasm parser supplies the provenance
// pair, the host records it against the fetch it already booked.
func (s *Store) RecordIngest(in Ingest) {
	if s == nil || s.db == nil {
		return
	}
	id := SourceID(in.ProviderID, in.SourceName)
	if id == "" {
		return
	}
	at := in.At
	if at.IsZero() {
		at = s.now()
	}
	url := strings.TrimSpace(in.SourceURL)

	s.mu.Lock()
	defer s.mu.Unlock()

	// Pull size: prefer the raw payload the parser handed back; fall back to
	// the bytes the egress connector actually read for this URL.
	pullBytes := in.PullBytes
	var (
		fetchStatus   int
		fetchErr      string
		fetchDuration int64
		fetchAt       int64
		fetchSeq      int64
	)
	if url != "" {
		row := s.db.QueryRow(
			`SELECT last_status, last_bytes, last_duration_ms, last_error, last_at, fetch_count FROM fetch_events WHERE url = ?`, url)
		var bytesRead int64
		if err := row.Scan(&fetchStatus, &bytesRead, &fetchDuration, &fetchErr, &fetchAt, &fetchSeq); err == nil {
			if pullBytes <= 0 {
				pullBytes = bytesRead
			}
		}
	}
	retrievedAt := fetchAt
	if retrievedAt <= 0 {
		retrievedAt = unixOrZero(at)
	}

	// "Repeated" means the PUBLISHER served the same bytes on a NEW pull — not
	// that a single payload produced a second schema. A pull is new when the
	// URL's fetch counter has advanced since this source's last ingest.
	var (
		priorBatch    string
		priorFetchSeq int64
		priorRepeated int
		priorSchemas  string
		priorRecords  int
		priorInserted int
	)
	_ = s.db.QueryRow(
		`SELECT last_batch_id, last_fetch_seq, last_batch_repeated, last_schemas, last_records, last_inserted
		 FROM source_metrics WHERE source_id = ?`, id).
		Scan(&priorBatch, &priorFetchSeq, &priorRepeated, &priorSchemas, &priorRecords, &priorInserted)

	samePull := fetchSeq != 0 && fetchSeq == priorFetchSeq

	repeated := priorRepeated
	if !samePull {
		repeated = 0
		if priorBatch != "" && in.BatchID != "" && priorBatch == in.BatchID {
			repeated = 1
		}
	}

	// Totals describe the PULL, not the last ingest call: one GP payload lands
	// as both OMM and MPE, and reporting only the final call made a
	// 500-record pull read as a 2-record pull.
	schemas := strings.TrimSpace(in.Schema)
	records := in.Records
	inserted := in.Inserted
	if samePull {
		schemas = appendSchema(priorSchemas, in.Schema)
		records += priorRecords
		inserted += priorInserted
	}

	if _, err := s.db.Exec(`
		INSERT INTO source_metrics (
			source_id, app_id, provider_id, source_name, source_url,
			last_retrieved_at, debounce_hours, last_pull_size_bytes,
			last_status, last_error, last_duration_ms,
			last_batch_id, last_batch_repeated, last_fetch_seq,
			last_schemas, last_records, last_inserted,
			fetch_count, ingest_count, updated_at,
			origin_id, origin_name, dataset_id
		) VALUES (?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, 1, 1, ?, ?, ?, ?)
		ON CONFLICT(source_id) DO UPDATE SET
			app_id               = CASE WHEN excluded.app_id = '' THEN source_metrics.app_id ELSE excluded.app_id END,
			provider_id          = excluded.provider_id,
			source_name          = excluded.source_name,
			source_url           = CASE WHEN excluded.source_url = '' THEN source_metrics.source_url ELSE excluded.source_url END,
			last_retrieved_at    = excluded.last_retrieved_at,
			debounce_hours       = excluded.debounce_hours,
			last_pull_size_bytes = excluded.last_pull_size_bytes,
			last_status          = excluded.last_status,
			last_error           = excluded.last_error,
			last_duration_ms     = excluded.last_duration_ms,
			last_batch_id        = excluded.last_batch_id,
			last_batch_repeated  = excluded.last_batch_repeated,
			last_fetch_seq       = excluded.last_fetch_seq,
			last_schemas         = excluded.last_schemas,
			last_records         = excluded.last_records,
			last_inserted        = excluded.last_inserted,
			ingest_count         = source_metrics.ingest_count + 1,
			updated_at           = excluded.updated_at,
			origin_id            = CASE WHEN excluded.origin_id = '' THEN source_metrics.origin_id ELSE excluded.origin_id END,
			origin_name          = CASE WHEN excluded.origin_name = '' THEN source_metrics.origin_name ELSE excluded.origin_name END,
			dataset_id           = CASE WHEN excluded.dataset_id = '' THEN source_metrics.dataset_id ELSE excluded.dataset_id END`,
		id, strings.TrimSpace(in.AppID), strings.TrimSpace(in.ProviderID), strings.TrimSpace(in.SourceName), url,
		retrievedAt, DefaultDebounceHours, pullBytes,
		fetchStatus, fetchErr, fetchDuration,
		in.BatchID, repeated, fetchSeq,
		schemas, records, inserted,
		unixOrZero(s.now()),
		strings.TrimSpace(in.OriginID), strings.TrimSpace(in.OriginName), strings.TrimSpace(in.DatasetID)); err != nil {
		log.Debugf("record ingest %s: %v", id, err)
		return
	}

	// A batch landed: whatever the app was struggling with, it is working now.
	// Reset the escalating backoff so a recovered source returns to its normal
	// cadence immediately rather than serving out a punishment window.
	s.clearAppFailuresLocked(in.AppID)
	// Records reached the store for this source, so any withdrawn claim is
	// answered. Lift the invalidation rather than leaving a recovered source
	// permanently flagged on the $APPS feed.
	s.clearInvalidationLocked(id)
}

// Invalidation is one ledger row whose success claim the record store could not
// corroborate. It is returned so the caller can log it by name and decide
// whether a flow's first fire has become due again.
type Invalidation struct {
	SourceID        string
	AppID           string
	ClaimedRecords  int
	ClaimedInserted int
	ClaimedSchemas  []string
	// LastRetrievedAt is the timestamp the row USED to carry, kept for the log
	// line so an operator can see which pull is being withdrawn.
	LastRetrievedAt *time.Time
}

// ReconcileAgainstStore withdraws every ledger success claim the record store
// cannot corroborate, and returns what it withdrew.
//
// THE DEFECT CLASS. This ledger and the record store are deliberately separate
// databases (see the package doc), which means they can be moved, restored, or
// lost INDEPENDENTLY. When a ledger arrives somewhere its records did not —
// exactly what a node migration that copies source-metrics.db but not the store
// produces — every row in it is a lie that the debounce gate then enforces: the
// node believes it holds 68k SATCAT rows, refuses to re-fetch for 24 h, and
// serves nothing. The ledger gates retrieval, so a ledger that outlives its
// records is not a reporting glitch, it is a retrieval outage.
//
// THE RULE. A row claiming records for a source the store holds NO payload for
// is INVALID. Its success fields are cleared — last_retrieved_at, the batch
// identity, the schema/record/inserted totals, the ingest counter — so the
// debounce gate reads the source as never-successfully-ingested and lets a
// fresh, paced pull happen. Everything that is still TRUE is kept: the source
// URL, the owning app, the fetch counter, the publication projection.
//
// WHAT IS DELIBERATELY NOT TOUCHED. app_attempts. Attempt stamps are what stop
// a restart loop from becoming a fetch storm against a publisher, and they are
// true regardless of whether the records survived — this node DID ask. A
// reconciliation that also cleared them would turn every migration into a
// stampede. So an invalidated source becomes due only once its ATTEMPT window
// has also passed, which is the pacing the publisher is actually owed.
//
// held maps "<provider_id>/<source_name>" to the number of records the store
// holds for it (storage.FlatSQLStore.SourceRecordCounts). The caller must only
// pass evidence from a HYDRATED store: an empty map from a store that has not
// finished replaying its catalog would invalidate a healthy ledger.
func (s *Store) ReconcileAgainstStore(held map[string]int64) ([]Invalidation, error) {
	if s == nil || s.db == nil {
		return nil, nil
	}
	s.mu.Lock()
	defer s.mu.Unlock()

	rows, err := s.db.Query(`
		SELECT source_id, app_id, last_retrieved_at, last_schemas, last_records, last_inserted, ingest_count
		FROM source_metrics
		WHERE (last_records > 0 OR last_inserted > 0 OR ingest_count > 0)
		  AND invalidated_at = 0
		ORDER BY source_id ASC`)
	if err != nil {
		return nil, fmt.Errorf("sourcemetrics: list claims to reconcile: %w", err)
	}
	var suspect []Invalidation
	for rows.Next() {
		var (
			inv         Invalidation
			retrieved   int64
			schemas     string
			ingestCount int64
		)
		if err := rows.Scan(&inv.SourceID, &inv.AppID, &retrieved, &schemas,
			&inv.ClaimedRecords, &inv.ClaimedInserted, &ingestCount); err != nil {
			rows.Close()
			return nil, fmt.Errorf("sourcemetrics: scan claim to reconcile: %w", err)
		}
		if held[inv.SourceID] > 0 {
			continue
		}
		inv.ClaimedSchemas = splitSchemas(schemas)
		inv.LastRetrievedAt = timeOrNil(retrieved)
		suspect = append(suspect, inv)
	}
	if err := rows.Err(); err != nil {
		rows.Close()
		return nil, fmt.Errorf("sourcemetrics: iterate claims to reconcile: %w", err)
	}
	rows.Close()
	if len(suspect) == 0 {
		return nil, nil
	}

	now := unixOrZero(s.now())
	invalidated := make([]Invalidation, 0, len(suspect))
	for _, inv := range suspect {
		reason := fmt.Sprintf("ledger claimed %d record(s) (%d inserted) the record store does not hold",
			inv.ClaimedRecords, inv.ClaimedInserted)
		if _, err := s.db.Exec(`
			UPDATE source_metrics SET
				last_retrieved_at   = 0,
				last_batch_id       = '',
				last_batch_repeated = 0,
				last_fetch_seq      = 0,
				last_schemas        = '',
				last_records        = 0,
				last_inserted       = 0,
				ingest_count        = 0,
				invalidated_at      = ?,
				invalidated_reason  = ?,
				updated_at          = ?
			WHERE source_id = ?`, now, reason, now, inv.SourceID); err != nil {
			log.Warnf("sourcemetrics: could not invalidate ledger row %s: %v", inv.SourceID, err)
			continue
		}
		log.Warnf("sourcemetrics: ledger row %s (app %s) claimed %d record(s) / %d inserted%s that the record store does not hold; withdrawing the claim — the source now reads as never successfully ingested and its debounce gate is open (attempt stamps kept)",
			inv.SourceID, inv.AppID, inv.ClaimedRecords, inv.ClaimedInserted, formatSchemaSuffix(inv.ClaimedSchemas))
		invalidated = append(invalidated, inv)
	}
	return invalidated, nil
}

// formatSchemaSuffix renders " [CAT.fbs,OMM.fbs]" for a log line, or "" when
// the row never recorded which schemas it produced.
func formatSchemaSuffix(schemas []string) string {
	if len(schemas) == 0 {
		return ""
	}
	return " [" + strings.Join(schemas, ",") + "]"
}

// clearInvalidationLocked lifts an invalidation once a real batch lands for the
// source. Without this the row would carry a stale "invalid" marker forever and
// the $APPS feed would keep reporting a source that has since recovered.
func (s *Store) clearInvalidationLocked(sourceID string) {
	if _, err := s.db.Exec(
		`UPDATE source_metrics SET invalidated_at = 0, invalidated_reason = '' WHERE source_id = ? AND invalidated_at <> 0`,
		sourceID); err != nil {
		log.Debugf("clear invalidation %s: %v", sourceID, err)
	}
}

// RecordPNM books the latest publication notification for a source. The
// authoritative PNM lives in the record store; this is the durable projection
// the $APPS feed reads so "last PNM" survives a restart and stays available
// even when the store is busy.
func (s *Store) RecordPNM(providerID, sourceName string, p PNM) {
	if s == nil || s.db == nil {
		return
	}
	id := SourceID(providerID, sourceName)
	if id == "" || strings.TrimSpace(p.CID) == "" {
		return
	}
	s.mu.Lock()
	defer s.mu.Unlock()
	now := unixOrZero(s.now())
	if _, err := s.db.Exec(`
		INSERT INTO source_metrics (
			source_id, provider_id, source_name,
			debounce_hours,
			last_pnm_id, last_pnm_cid, last_pnm_schema, last_pnm_feed_head, last_pnm_records, last_pnm_at,
			updated_at
		) VALUES (?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?)
		ON CONFLICT(source_id) DO UPDATE SET
			last_pnm_id        = excluded.last_pnm_id,
			last_pnm_cid       = excluded.last_pnm_cid,
			last_pnm_schema    = excluded.last_pnm_schema,
			last_pnm_feed_head = excluded.last_pnm_feed_head,
			last_pnm_records   = excluded.last_pnm_records,
			last_pnm_at        = excluded.last_pnm_at,
			updated_at         = excluded.updated_at`,
		id, strings.TrimSpace(providerID), strings.TrimSpace(sourceName),
		DefaultDebounceHours,
		p.ID, p.CID, p.Schema, p.FeedHead, p.RecordCount, unixOrZero(p.PublishedAt),
		now); err != nil {
		log.Debugf("record pnm %s: %v", id, err)
	}
}

// Sources returns every ledger row, most recently retrieved first.
func (s *Store) Sources() ([]Source, error) {
	if s == nil || s.db == nil {
		return nil, nil
	}
	s.mu.Lock()
	defer s.mu.Unlock()
	rows, err := s.db.Query(`
		SELECT source_id, app_id, provider_id, source_name, source_url,
		       last_retrieved_at, debounce_hours, last_pull_size_bytes,
		       last_status, last_error, last_duration_ms,
		       last_batch_id, last_batch_repeated,
		       last_schemas, last_records, last_inserted,
		       fetch_count, ingest_count,
		       last_pnm_id, last_pnm_cid, last_pnm_schema, last_pnm_feed_head, last_pnm_records, last_pnm_at,
		       invalidated_at, invalidated_reason,
		       origin_id, origin_name, dataset_id
		FROM source_metrics
		ORDER BY last_retrieved_at DESC, source_id ASC`)
	if err != nil {
		return nil, fmt.Errorf("sourcemetrics: list sources: %w", err)
	}
	defer rows.Close()

	out := make([]Source, 0, 8)
	for rows.Next() {
		var (
			src         Source
			retrieved   int64
			repeated    int
			schemas     string
			pnmID       string
			pnmCID      string
			pnmSchema   string
			pnmFeedHead string
			pnmRecords  int
			pnmAt       int64
			invalidated int64
		)
		if err := rows.Scan(&src.SourceID, &src.AppID, &src.ProviderID, &src.SourceName, &src.SourceURL,
			&retrieved, &src.DebounceHours, &src.LastPullSizeBytes,
			&src.LastStatus, &src.LastError, &src.LastDurationMs,
			&src.LastBatchID, &repeated,
			&schemas, &src.LastRecords, &src.LastInserted,
			&src.FetchCount, &src.IngestCount,
			&pnmID, &pnmCID, &pnmSchema, &pnmFeedHead, &pnmRecords, &pnmAt,
			&invalidated, &src.InvalidatedReason,
			&src.OriginID, &src.OriginName, &src.DatasetID); err != nil {
			return nil, fmt.Errorf("sourcemetrics: scan source: %w", err)
		}
		src.Origin = "retrieved"
		src.Invalidated = invalidated > 0
		src.InvalidatedAt = timeOrNil(invalidated)
		if !src.Invalidated {
			src.InvalidatedReason = ""
		}
		src.LastSchemas = splitSchemas(schemas)
		src.LastRetrievedAt = timeOrNil(retrieved)
		src.LastBatchRepeated = repeated == 1
		if src.DebounceHours <= 0 {
			src.DebounceHours = DefaultDebounceHours
		}
		if pnmCID != "" {
			src.LastPNM = &PNM{
				ID:          pnmID,
				CID:         pnmCID,
				Schema:      pnmSchema,
				FeedHead:    pnmFeedHead,
				RecordCount: pnmRecords,
			}
			if t := timeOrNil(pnmAt); t != nil {
				src.LastPNM.PublishedAt = *t
			}
		}
		out = append(out, src)
	}
	return out, rows.Err()
}

// recordValidatorsLocked stores the response validators for a URL. Caller
// holds s.mu. Empty values never erase a stored validator.
func (s *Store) recordValidatorsLocked(url, etag, lastModified string) {
	etag = strings.TrimSpace(etag)
	lastModified = strings.TrimSpace(lastModified)
	if _, err := s.db.Exec(`
		INSERT INTO fetch_events (url, last_etag, last_modified)
		VALUES (?, ?, ?)
		ON CONFLICT(url) DO UPDATE SET
			last_etag     = CASE WHEN excluded.last_etag = '' THEN fetch_events.last_etag ELSE excluded.last_etag END,
			last_modified = CASE WHEN excluded.last_modified = '' THEN fetch_events.last_modified ELSE excluded.last_modified END`,
		strings.TrimSpace(url), etag, lastModified); err != nil {
		log.Debugf("record validators %s: %v", url, err)
	}
}

// RecordValidators books the ETag / Last-Modified a 2xx response carried for
// a URL, so the next request for the same bytes can present them
// (If-None-Match / If-Modified-Since) and be answered 304. Called from the
// HTTP egress connector; never fails the caller.
func (s *Store) RecordValidators(url, etag, lastModified string) {
	if s == nil || s.db == nil {
		return
	}
	url = strings.TrimSpace(url)
	if url == "" || (strings.TrimSpace(etag) == "" && strings.TrimSpace(lastModified) == "") {
		return
	}
	s.mu.Lock()
	defer s.mu.Unlock()
	s.recordValidatorsLocked(url, etag, lastModified)
}

// Validators returns the stored response validators for a URL ("" when the
// URL was never fetched or the publisher sent none).
func (s *Store) Validators(url string) (etag, lastModified string) {
	if s == nil || s.db == nil {
		return "", ""
	}
	url = strings.TrimSpace(url)
	if url == "" {
		return "", ""
	}
	s.mu.Lock()
	defer s.mu.Unlock()
	if err := s.db.QueryRow(
		`SELECT last_etag, last_modified FROM fetch_events WHERE url = ?`, url).Scan(&etag, &lastModified); err != nil {
		return "", ""
	}
	return strings.TrimSpace(etag), strings.TrimSpace(lastModified)
}

// FetchEvent returns the last retrieval booked for a URL: its HTTP status,
// duration, the running fetch counter, when it happened (zero when never) and
// the validators the last 2xx carried.
func (s *Store) FetchEvent(url string) (status int, durationMs, count int64, at time.Time, etag, lastModified string) {
	if s == nil || s.db == nil {
		return 0, 0, 0, time.Time{}, "", ""
	}
	url = strings.TrimSpace(url)
	if url == "" {
		return 0, 0, 0, time.Time{}, "", ""
	}
	s.mu.Lock()
	defer s.mu.Unlock()
	var atUnix int64
	if err := s.db.QueryRow(
		`SELECT last_status, last_duration_ms, fetch_count, last_at, last_etag, last_modified FROM fetch_events WHERE url = ?`,
		url).Scan(&status, &durationMs, &count, &atUnix, &etag, &lastModified); err != nil {
		return 0, 0, 0, time.Time{}, "", ""
	}
	if t := timeOrNil(atUnix); t != nil {
		at = *t
	}
	return status, durationMs, count, at, strings.TrimSpace(etag), strings.TrimSpace(lastModified)
}
