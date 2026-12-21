package main

import (
	"context"
	"fmt"
	"net/http"
	"sync"
	"time"

	"github.com/spacedatanetwork/sdn-server/internal/api"
	"github.com/spacedatanetwork/sdn-server/internal/auth"
	"github.com/spacedatanetwork/sdn-server/internal/metrics"
	"github.com/spacedatanetwork/sdn-server/internal/ops"
)

// healthDeps is what the operator-facing health surface needs from the daemon.
// Every probe is optional: a nil probe reports that component as absent.
type healthDeps struct {
	// engineReady answers whether the FlatSQL engine is linked and answering.
	// It may block while the store rebuilds a poisoned engine, so the
	// readiness handler bounds it with readyProbeTimeout instead of waiting
	// (reads never wait on the data layer — owner 2026-09-02).
	engineReady func() bool
	// dataReady reports whether mounted data services have completed warmup.
	// Nil means this node does not require a separate data-serving check.
	dataReady func() bool
	// peerCount reports connected libp2p peers, or -1 when the host is down.
	peerCount func() int
	// storeless marks a node that opens no record store by design (mode:
	// edge; internal/node skips the store). Its engine and data checks can
	// never pass, so its readiness is the libp2p host alone. Without this an
	// edge node answered 503 for its whole life, and the update helper, which
	// gates on /ready, reverted every update it installed.
	storeless bool
	// requireAuth and authHandler gate /metrics exactly like every other
	// operator surface: the numbers describe the HOST, not public data.
	requireAuth bool
	authHandler *auth.Handler
	// probeTimeout bounds engineReady; zero means readyProbeTimeout.
	probeTimeout time.Duration
	// reachability returns the node's own view of whether remote peers can
	// dial it (node.ReachabilitySnapshot). Nil means the host is not up.
	reachability func() any
	// alerts is the node's operational alert registry. /health reports its
	// severity COUNTS (a probe gets a number, never a subject) and
	// /api/v1/status/alerts serves the full list to an operator session.
	// Nil is tolerated and reports a node with nothing wrong.
	alerts *ops.Registry
	// diskGuard measures free disk and Kubo repo size for /health and maintains
	// the KindDiskLow alert (stack #3252). Nil omits the storage field.
	diskGuard *api.DiskHealthGuard
}

const readyProbeTimeout = 2 * time.Second

// mountHealthRoutes serves the load-balancer and monitoring surface (OPS-08):
//
//	GET /health, /api/v1/health   200 {"status":"ok|degraded","alerts":{…}}
//	GET /ready,  /api/v1/ready    200 "ready"       store linked, engine answering, host up
//	                              503 "not ready: …" with the first failing component
//	GET /api/v1/status/alerts     the active alerts in full; operator session required
//	GET /api/v1/status/reachability  can remote peers dial this node; operator session
//	GET /metrics                  Prometheus text; operator session required
//
// /health and /ready are anonymous by design (a probe cannot sign in) and
// disclose nothing beyond a status word and a count per alert severity. The
// HTTP status of /health is unchanged by degradation: a failing CelesTrak lane
// is not a reason for a load balancer to pull the node out of rotation, it is
// a reason for an operator to look.
func mountHealthRoutes(mux *http.ServeMux, deps healthDeps) func(context.Context) string {
	probe := &boundedReadinessProbe{}
	var storageProbe func(context.Context) *api.HealthStorage
	if deps.diskGuard != nil {
		storageProbe = deps.diskGuard.Evaluate
	}
	health := api.HealthHandlerWithStorage(deps.alerts, storageProbe)
	ready := func(w http.ResponseWriter, r *http.Request) {
		if r.Method != http.MethodGet && r.Method != http.MethodHead {
			http.Error(w, "method not allowed", http.StatusMethodNotAllowed)
			return
		}
		w.Header().Set("Content-Type", "text/plain; charset=utf-8")
		w.Header().Set("Cache-Control", "no-store")
		if reason := probe.check(r.Context(), deps); reason != "" {
			w.WriteHeader(http.StatusServiceUnavailable)
			_, _ = fmt.Fprintf(w, "not ready: %s\n", reason)
			return
		}
		_, _ = fmt.Fprintln(w, "ready")
	}
	mux.HandleFunc("/health", health)
	mux.HandleFunc("/api/v1/health", health)
	mux.HandleFunc("/ready", ready)
	mux.HandleFunc("/api/v1/ready", ready)
	reachabilityHandler := api.ReachabilityHandler(deps.reachability)
	mux.HandleFunc(api.ReachabilityStatusPath, func(w http.ResponseWriter, r *http.Request) {
		gateAdminOnlyHandler(w, r, reachabilityHandler, deps.authHandler, deps.requireAuth)
	})
	alertsHandler := api.AlertsHandler(deps.alerts)
	mux.HandleFunc(api.AlertsStatusPath, func(w http.ResponseWriter, r *http.Request) {
		gateAdminOnlyHandler(w, r, alertsHandler, deps.authHandler, deps.requireAuth)
	})
	promHandler := metrics.Handler()
	mux.HandleFunc("/metrics", func(w http.ResponseWriter, r *http.Request) {
		gateAdminOnlyHandler(w, r, promHandler, deps.authHandler, deps.requireAuth)
	})
	return func(ctx context.Context) string { return probe.check(ctx, deps) }
}

// One outstanding probe is shared by all requests. A stuck store cannot create
// a new blocked goroutine every time a load balancer polls readiness.
type readinessAttempt struct {
	done   chan struct{}
	reason string
}

type boundedReadinessProbe struct {
	mu      sync.Mutex
	pending *readinessAttempt
}

func (p *boundedReadinessProbe) check(ctx context.Context, deps healthDeps) string {
	if ctx.Err() != nil {
		return "probe canceled"
	}
	p.mu.Lock()
	attempt := p.pending
	if attempt == nil {
		attempt = &readinessAttempt{done: make(chan struct{})}
		p.pending = attempt
		go func() {
			attempt.reason = notReadyReason(deps)
			p.mu.Lock()
			close(attempt.done)
			p.pending = nil
			p.mu.Unlock()
		}()
	}
	p.mu.Unlock()
	timeout := deps.probeTimeout
	if timeout <= 0 {
		timeout = readyProbeTimeout
	}
	timer := time.NewTimer(timeout)
	defer timer.Stop()
	select {
	case <-attempt.done:
		return attempt.reason
	case <-ctx.Done():
		return "probe canceled"
	case <-timer.C:
		return "readiness probe busy"
	}
}

// readinessOverride, when set, is the reason /ready always answers 503. It is
// empty in every shipped build; only a build with the sdn_e2e_not_ready tag
// sets it (health_not_ready_e2e.go), so the update lane's real-daemon E2E can
// install a build that runs and is never ready, and watch the helper revert it.
var readinessOverride string

// hangBeforeStoreOpen, when set, stops the daemon for good before it opens its
// store. Only the sdn_e2e_hang_before_store test build sets it.
var hangBeforeStoreOpen bool

// crashAtStart, when set, makes the daemon exit with an error before it opens
// its store. Only the sdn_e2e_crash_at_start test build sets it.
var crashAtStart bool

// notReadyReason names the first unavailable component. The shared caller
// bounds every callback, including a blocked peer-count read.
func notReadyReason(deps healthDeps) string {
	if readinessOverride != "" {
		return readinessOverride
	}
	if deps.storeless {
		if deps.peerCount == nil || deps.peerCount() < 0 {
			return "libp2p host down"
		}
		return ""
	}
	if deps.engineReady == nil {
		return "store not linked"
	}
	if deps.dataReady != nil && !deps.dataReady() {
		return "data services warming"
	}
	if !deps.engineReady() {
		return "engine not answering"
	}
	if deps.peerCount == nil || deps.peerCount() < 0 {
		return "libp2p host down"
	}
	return ""
}

// startPublicationAlertChecksWhenReady starts the checks of the failed
// batches the last run stopped with (api StartPublicationAlertChecks) once
// trialDone is closed (an update's trial is over, or none runs) and the node
// answers ready. With no readiness check (admin listener off) they start
// once trialDone is closed.
func startPublicationAlertChecksWhenReady(ctx context.Context, publications *api.ConcreteDatasetPublicationService, readiness func(context.Context) string, trialDone <-chan struct{}) {
	select {
	case <-ctx.Done():
		return
	case <-trialDone:
	}
	for readiness != nil {
		probeCtx, cancel := context.WithTimeout(ctx, readyProbeTimeout+time.Second)
		reason := readiness(probeCtx)
		cancel()
		if reason == "" {
			break
		}
		select {
		case <-ctx.Done():
			return
		case <-time.After(2 * time.Second):
		}
	}
	publications.StartPublicationAlertChecks()
}
