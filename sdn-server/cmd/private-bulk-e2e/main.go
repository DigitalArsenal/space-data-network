// private-bulk-e2e proves that a standard this node keeps private
// (storage.private_schemas) is never served on the anonymous
// "/api/v1/data/<code>/bulk" route, while a public standard still is
// (stack #3416).
//
//	cmd/private-bulk-e2e/run.sh [--binary <node>] [--flow <data-retrieval flow dist>]
//
// The flow defaults to ../space-data-network-modules/flows/data-retrieval/dist
// beside this checkout (the stack layout). The node boots isolated with
// storage.private_schemas [EPM.fbs] and the flow mounted at /api/v1/data/, as
// host-01 runs it, its storage_query approved for the flow's module hash (the
// operator's approval). Three $EPM and three $EGP records are published through
// the loopback console. Then:
//
//   - a remote anonymous caller (X-Forwarded-For, as behind Cloudflare) gets
//     egp/bulk 200 with the three $EGP records and CORS for its Origin;
//   - the same caller asking for epm/bulk is refused (not 2xx) and the answer
//     holds no $EPM record;
//   - the loopback console (the operator) still reads epm/bulk: 200 with the
//     three $EPM records.
//
// Exit 0 PASS, 1 FAIL.
package main

import (
	"bytes"
	"context"
	"crypto/sha256"
	"encoding/binary"
	"encoding/hex"
	"encoding/json"
	"flag"
	"fmt"
	"io"
	"net"
	"net/http"
	"net/url"
	"os"
	"os/exec"
	"path/filepath"
	"sort"
	"strings"
	"syscall"
	"time"

	"github.com/DigitalArsenal/spacedatastandards.org/lib/go/EGP"
	"github.com/DigitalArsenal/spacedatastandards.org/lib/go/EPM"
	flatbuffers "github.com/google/flatbuffers/go"
	"github.com/spacedatanetwork/sdn-server/internal/sds"
)

const (
	origin   = "https://e2e-3416.example"
	provider = "e2e-provider-3416"
	remoteIP = "203.0.113.7"
)

var failures []string

func check(ok bool, format string, args ...any) {
	line := fmt.Sprintf(format, args...)
	if ok {
		fmt.Println("PASS " + line)
		return
	}
	fmt.Println("FAIL " + line)
	failures = append(failures, line)
}

// moduleSection is the module bytes before a publication trailer (the
// capability policy's identity): a trailer ends with the record collection's
// length (u32 little-endian) and the magic "$REC".
func moduleSection(b []byte) []byte {
	n := len(b)
	if n < 8 || string(b[n-4:]) != "$REC" {
		return b
	}
	at := n - 8 - int(binary.LittleEndian.Uint32(b[n-8:n-4]))
	if at < 0 {
		return b
	}
	return b[:at]
}

func egp(i int) []byte {
	b := flatbuffers.NewBuilder(256)
	id := b.CreateString(fmt.Sprintf("e2e-3416-group-%d", i))
	name := b.CreateString(fmt.Sprintf("Group %d", i))
	updated := b.CreateString("2026-12-20T23:40:00Z")
	EGP.EGPStart(b)
	EGP.EGPAddGROUP_ID(b, id)
	EGP.EGPAddNAME(b, name)
	EGP.EGPAddUPDATED_AT(b, updated)
	EGP.FinishEGPBuffer(b, EGP.EGPEnd(b))
	return b.FinishedBytes()
}

func epm(i int) []byte {
	return sds.NewEPMBuilder().
		WithDN(fmt.Sprintf("CN=e2e-3416-person-%d", i)).
		WithLegalName(fmt.Sprintf("Private Person %d", i)).
		WithEmail(fmt.Sprintf("person-%d@e2e-3416.example", i)).
		Build()
}

// frames splits a size-prefixed stream; zero-length prefixes are padding.
func frames(body []byte) ([][]byte, error) {
	var out [][]byte
	for at := 0; at+4 <= len(body); {
		size := int(binary.LittleEndian.Uint32(body[at:]))
		at += 4
		if size == 0 {
			continue
		}
		if at+size > len(body) {
			return out, fmt.Errorf("a %d-byte frame runs past the %d-byte body", size, len(body))
		}
		out = append(out, body[at:at+size])
		at += size
	}
	return out, nil
}

type answer struct {
	status int
	header http.Header
	body   []byte
}

func get(ctx context.Context, base, path string, remote bool) answer {
	req, _ := http.NewRequestWithContext(ctx, http.MethodGet, base+path, nil)
	req.Header.Set("Origin", origin)
	if remote {
		req.Header.Set("X-Forwarded-For", remoteIP)
	}
	resp, err := http.DefaultClient.Do(req)
	if err != nil {
		return answer{status: -1, header: http.Header{}, body: []byte(err.Error())}
	}
	defer resp.Body.Close()
	body, _ := io.ReadAll(resp.Body)
	return answer{status: resp.StatusCode, header: resp.Header, body: body}
}

func publish(ctx context.Context, base, schema, batch string, records [][]byte) (int, string) {
	var body bytes.Buffer
	for _, r := range records {
		var prefix [4]byte
		binary.LittleEndian.PutUint32(prefix[:], uint32(len(r)))
		body.Write(prefix[:])
		body.Write(r)
	}
	q := url.Values{"provider_id": {provider}, "source_name": {strings.ToLower(strings.TrimSuffix(schema, ".fbs")) + "-e2e-3416"}, "batch_id": {batch}}
	req, _ := http.NewRequestWithContext(ctx, http.MethodPost, base+"/api/v1/data/publish/batch/"+schema+"?"+q.Encode(), &body)
	req.Header.Set("Content-Type", "application/octet-stream")
	resp, err := http.DefaultClient.Do(req)
	if err != nil {
		return -1, err.Error()
	}
	defer resp.Body.Close()
	text, _ := io.ReadAll(io.LimitReader(resp.Body, 300))
	return resp.StatusCode, string(text)
}

func freePort() int {
	l, err := net.Listen("tcp", "127.0.0.1:0")
	if err != nil {
		panic(err)
	}
	defer l.Close()
	return l.Addr().(*net.TCPAddr).Port
}

func main() {
	binaryPath := flag.String("binary", "", "node binary")
	flowDist := flag.String("flow", filepath.Join("..", "space-data-network-modules", "flows", "data-retrieval", "dist"), "data-retrieval flow dist")
	flag.Parse()
	started := time.Now()
	if err := run(*binaryPath, *flowDist); err != nil {
		check(false, "%v", err)
	}
	if len(failures) > 0 {
		fmt.Printf("PRIVATE-BULK-E2E FAIL (%d) in %.1f s\n", len(failures), time.Since(started).Seconds())
		os.Exit(1)
	}
	fmt.Printf("PRIVATE-BULK-E2E PASS in %.1f s\n", time.Since(started).Seconds())
}

func run(binaryPath, flowDist string) error {
	if binaryPath == "" {
		return fmt.Errorf("--binary is required")
	}
	flowDist, _ = filepath.Abs(flowDist)
	wasm, err := os.ReadFile(filepath.Join(flowDist, "runtime.wasm"))
	if err != nil {
		return fmt.Errorf("data-retrieval flow: %w", err)
	}
	sum := sha256.Sum256(moduleSection(wasm))
	hash := hex.EncodeToString(sum[:])

	home, err := os.MkdirTemp("", "private-bulk-e2e-")
	if err != nil {
		return err
	}
	defer os.RemoveAll(home)
	store := filepath.Join(home, "data")
	if err := os.MkdirAll(filepath.Join(store, "modules"), 0o755); err != nil {
		return err
	}
	policy, _ := json.Marshal(map[string]any{"version": 1, "approvals": []map[string]any{{
		"module_hash": hash, "capability": "storage_query", "plugin_id": "com.digitalarsenal.flows.data-retrieval",
		"approved_at": time.Now().UTC().Format(time.RFC3339), "approved_by": "private-bulk-e2e", "note": "stack #3416 E2E",
	}}})
	if err := os.WriteFile(filepath.Join(store, "modules", "capability_policy.json"), policy, 0o644); err != nil {
		return err
	}
	if userHome, err := os.UserHomeDir(); err == nil {
		aot := filepath.Join(userHome, "Library", "Caches", "flatsql-aot")
		if _, err := os.Stat(aot); err == nil {
			_ = os.MkdirAll(filepath.Join(home, "Library", "Caches"), 0o755)
			_ = os.Symlink(aot, filepath.Join(home, "Library", "Caches", "flatsql-aot"))
		}
	}
	port, kuboAPI, kuboGateway := freePort(), freePort(), freePort()
	config := filepath.Join(home, "config.yaml")
	yaml := strings.Join([]string{
		"mode: full",
		"network:", "  listen:", "    - /ip4/127.0.0.1/tcp/0", "  bootstrap: []", "  edge_relays: []", "  enable_relay: false",
		"storage:", fmt.Sprintf("  path: %q", store), "  max_size: 1GB", "  private_schemas:", "    - EPM.fbs",
		"peers:", "  strict_mode: false", "  enable_dht: false", "  enable_mdns: false",
		"admin:", "  enabled: true", fmt.Sprintf("  listen_addr: \"127.0.0.1:%d\"", port), "  require_auth: true", "  tls_mode: disabled",
		"  local_console: true", "  remote_requires_sealed: true",
		fmt.Sprintf("  ipfs_api_url: \"http://127.0.0.1:%d\"", kuboAPI), fmt.Sprintf("  ipfs_gateway_url: \"http://127.0.0.1:%d\"", kuboGateway),
		"publishing:", "  enabled: true",
		"flows:", "  enabled: true", "  mounts:", "    - path: /api/v1/data/", fmt.Sprintf("      flow: %q", flowDist), "      pool: 1",
		"setup:", fmt.Sprintf("  data_path: %q", store), "",
	}, "\n")
	if err := os.WriteFile(config, []byte(yaml), 0o644); err != nil {
		return err
	}
	logFile, err := os.Create(filepath.Join(home, "daemon.log"))
	if err != nil {
		return err
	}
	cmd := exec.Command(binaryPath, "daemon", "--allow-multi-daemon", "--config", config)
	cmd.Dir, cmd.Stdout, cmd.Stderr = home, logFile, logFile
	cmd.Env = append(os.Environ(), "HOME="+home)
	cmd.SysProcAttr = &syscall.SysProcAttr{Setpgid: true}
	if err := cmd.Start(); err != nil {
		return err
	}
	exited := make(chan error, 1)
	go func() { exited <- cmd.Wait() }()
	defer func() {
		_ = syscall.Kill(-cmd.Process.Pid, syscall.SIGTERM)
		select {
		case <-exited:
		case <-time.After(30 * time.Second):
			_ = syscall.Kill(-cmd.Process.Pid, syscall.SIGKILL)
			<-exited
		}
	}()
	tail := func() string {
		b, _ := os.ReadFile(filepath.Join(home, "daemon.log"))
		lines := strings.Split(strings.TrimSpace(string(b)), "\n")
		if len(lines) > 8 {
			lines = lines[len(lines)-8:]
		}
		return strings.Join(lines, "\n  ")
	}

	base := fmt.Sprintf("http://127.0.0.1:%d", port)
	ctx, cancel := context.WithTimeout(context.Background(), 4*time.Minute)
	defer cancel()
	t0 := time.Now()
	for up := false; !up; {
		select {
		case err := <-exited:
			exited <- err
			return fmt.Errorf("node exited before health (%v):\n  %s", err, tail())
		case <-ctx.Done():
			return fmt.Errorf("no health 200 in time:\n  %s", tail())
		case <-time.After(500 * time.Millisecond):
		}
		if resp, err := http.Get(base + "/api/v1/health"); err == nil {
			resp.Body.Close()
			up = resp.StatusCode == http.StatusOK
		}
	}
	fmt.Printf("PASS boot: pid %d, health 200 after %.1f s (flow module %s…)\n", cmd.Process.Pid, time.Since(t0).Seconds(), hash[:16])

	if status, text := publish(ctx, base, "EGP.fbs", "egp-0001", [][]byte{egp(1), egp(2), egp(3)}); status/100 != 2 {
		return fmt.Errorf("publish $EGP: HTTP %d %s", status, text)
	}
	status, text := publish(ctx, base, "EPM.fbs", "epm-0001", [][]byte{epm(1), epm(2), epm(3)})
	fmt.Printf("publish: 3 $EGP stored; 3 $EPM answered HTTP %d %s\n", status, strings.TrimSpace(text))

	// The remote anonymous caller.
	pub := get(ctx, base, "/api/v1/data/egp/bulk", true)
	fs, ferr := frames(pub.body)
	ids := []string{}
	for _, f := range fs {
		if EGP.EGPBufferHasIdentifier(f) {
			ids = append(ids, string(EGP.GetRootAsEGP(f, 0).GROUP_ID()))
		}
	}
	sort.Strings(ids)
	check(pub.status == http.StatusOK && ferr == nil && strings.Join(ids, ",") == "e2e-3416-group-1,e2e-3416-group-2,e2e-3416-group-3",
		"anonymous egp/bulk: HTTP %d, $EGP %v (want 200 and the three published)", pub.status, ids)
	check(pub.header.Get("Access-Control-Allow-Origin") == origin, "anonymous egp/bulk: access-control-allow-origin %q", pub.header.Get("Access-Control-Allow-Origin"))

	private := get(ctx, base, "/api/v1/data/epm/bulk", true)
	leaked := bytes.Contains(private.body, []byte("$EPM")) || bytes.Contains(private.body, []byte("Private Person"))
	check(private.status/100 != 2 && !leaked, "anonymous epm/bulk (private on this node): HTTP %d, $EPM in the answer %v (want refused, none)", private.status, leaked)

	// The operator still reads its private standard.
	admin := get(ctx, base, "/api/v1/data/epm/bulk", false)
	af, aerr := frames(admin.body)
	names := []string{}
	for _, f := range af {
		if EPM.EPMBufferHasIdentifier(f) {
			names = append(names, string(EPM.GetRootAsEPM(f, 0).LEGAL_NAME()))
		}
	}
	sort.Strings(names)
	check(admin.status == http.StatusOK && aerr == nil && len(names) == 3, "loopback console epm/bulk: HTTP %d, $EPM %v (want 200 and the three published)", admin.status, names)

	if len(failures) > 0 {
		fmt.Printf("daemon log tail:\n  %s\n", tail())
	}
	return nil
}
