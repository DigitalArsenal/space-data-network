// update-channel-e2e-daemon is the throwaway node of the update channel E2E
// (sdn-server/cmd/update-channel-e2e): a small program standing in for the
// daemon of one bundle. Every "build" of it is this binary plus a trailer, so
// every build has its own sha256, which the update gate checks.
//
//	update-channel-e2e-daemon                      the daemon: the real update
//	                                               control handler and the real
//	                                               identity, on the address in
//	                                               <bundle root>/e2e-fixture.json
//	update-channel-e2e-daemon prewarm-aot -c <cfg> what the node runs, from the
//	                                               NEW build, before it stops
//
// Both append their events to the node's events file, so the E2E can order
// them: the prewarm must come before the daemon's shutdown.
package main

import (
	"encoding/json"
	"fmt"
	"net"
	"net/http"
	"os"
	"os/signal"
	"path/filepath"
	"syscall"
	"time"

	"github.com/spacedatanetwork/sdn-server/internal/bundle"
	"github.com/spacedatanetwork/sdn-server/internal/update"
)

type fixture struct {
	Addr            string `json:"addr"`
	Events          string `json:"events"`
	ShutdownDelayMs int    `json:"shutdownDelayMs,omitempty"`
}

type event struct {
	Event   string    `json:"event"`
	PID     int       `json:"pid"`
	At      time.Time `json:"at"`
	Version string    `json:"version,omitempty"`
	Args    []string  `json:"args,omitempty"`
	Via     string    `json:"via,omitempty"`
}

func logEvent(path string, ev event) {
	ev.PID, ev.At = os.Getpid(), time.Now()
	line, _ := json.Marshal(ev)
	if f, err := os.OpenFile(path, os.O_APPEND|os.O_CREATE|os.O_WRONLY, 0o644); err == nil {
		_, _ = f.Write(append(line, '\n'))
		_ = f.Close()
	}
}

func readFixture(path string) (fixture, error) {
	var fx fixture
	raw, err := os.ReadFile(path)
	if err != nil {
		return fx, err
	}
	return fx, json.Unmarshal(raw, &fx)
}

func main() {
	if len(os.Args) > 1 && os.Args[1] == "prewarm-aot" {
		os.Exit(prewarm(os.Args[2:]))
	}
	os.Exit(daemon())
}

// prewarm records its arguments and takes a moment, as a compile would.
func prewarm(args []string) int {
	cfg := ""
	for i := 0; i+1 < len(args); i++ {
		if args[i] == "-c" || args[i] == "--config" {
			cfg = args[i+1]
		}
	}
	fx, err := readFixture(cfg)
	if err != nil {
		fmt.Fprintln(os.Stderr, "prewarm: no fixture config:", err)
		return 2
	}
	exe, _ := os.Executable()
	logEvent(fx.Events, event{Event: "prewarm", Args: append([]string{exe}, args...)})
	time.Sleep(300 * time.Millisecond)
	return 0
}

func daemon() int {
	layout := bundle.ResolveCurrent()
	if layout.Root == "" {
		fmt.Fprintln(os.Stderr, "not running from a bundle")
		return 2
	}
	fx, err := readFixture(filepath.Join(layout.Root, "e2e-fixture.json"))
	if err != nil {
		fmt.Fprintln(os.Stderr, "no fixture config:", err)
		return 2
	}
	identity := update.RunningIdentity()
	shutdown := make(chan string, 2)
	mux := http.NewServeMux()
	mux.Handle(update.ControlShutdownPath, update.NewControlHandler(update.ControlHandlerOptions{
		BundleRoot: layout.Root,
		Shutdown:   func() { shutdown <- "update-handshake" },
	}))
	mux.HandleFunc("/api/v1/id", func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Content-Type", "application/json")
		_ = json.NewEncoder(w).Encode(identity)
	})
	mux.HandleFunc("/api/v1/ready", func(w http.ResponseWriter, r *http.Request) { w.WriteHeader(http.StatusOK) })
	listener, err := net.Listen("tcp", fx.Addr)
	if err != nil {
		logEvent(fx.Events, event{Event: "listen-failed"})
		return 4
	}
	go func() { _ = http.Serve(listener, mux) }()
	signals := make(chan os.Signal, 1)
	signal.Notify(signals, syscall.SIGTERM, syscall.SIGINT)
	go func() { <-signals; shutdown <- "SIGTERM" }()
	logEvent(fx.Events, event{Event: "started", Version: identity.BundleVersion})
	via := <-shutdown
	logEvent(fx.Events, event{Event: "shutdown", Via: via, Version: identity.BundleVersion})
	_ = listener.Close()
	delay := 200 * time.Millisecond
	if fx.ShutdownDelayMs > 0 {
		delay = time.Duration(fx.ShutdownDelayMs) * time.Millisecond
	}
	time.Sleep(delay)
	logEvent(fx.Events, event{Event: "exit", Version: identity.BundleVersion})
	return 0
}
