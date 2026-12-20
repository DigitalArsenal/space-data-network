// remote-tier-e2e proves the record store's remote tier (storage.remote,
// stack #3224) on a real node binary against an in-process S3-compatible
// store (internal/remotepages/fakes3) with fault injection:
//
//	(a) real OMM records (design-data/omm-sample-25.fb) and synthetic bulk
//	    are stored, replicated, evicted, and read back byte-identical;
//	(b) after a cutover and a restart the records read back byte-identical
//	    from the object store;
//	(c) kill -9 during an upload, then restart: every acknowledged record
//	    is there, nothing else, and the remote copy verifies against the
//	    local files;
//	(d) with the store unreachable: a cold read is refused, typed, within a
//	    bounded wait while an unrouted lane answers; publishes continue and
//	    the lag is reported; the node boots;
//	(e) a second node on the same prefix is refused as writer;
//	(f) the unrouted lane's files are untouched by the tier (no holes, no
//	    objects);
//	(g) without storage.remote the node makes no tier state, no route and
//	    no object-store request.
//
//	remote-tier-e2e --binary <node> [--records 33000]
package main

import (
	"bytes"
	"context"
	"encoding/binary"
	"errors"
	"flag"
	"fmt"
	"io"
	"io/fs"
	"net"
	"net/http"
	"net/url"
	"os"
	"os/exec"
	"os/signal"
	"path/filepath"
	"sort"
	"strings"
	"syscall"
	"time"

	"github.com/DigitalArsenal/spacedatastandards.org/lib/go/QRP"
	flatbuffers "github.com/google/flatbuffers/go"

	"github.com/spacedatanetwork/sdn-server/internal/remotepages/fakes3"
	"github.com/spacedatanetwork/sdn-server/internal/sds"
)

const (
	streamType = "application/vnd.sdn.flatbuffers.stream"
	provider   = "e2e-provider"
	ommLane    = "tier-omm"
	catLane    = "tier-cat"
	bucket     = "sdn-e2e"
	region     = "auto"
	credLane   = "storage_r2"
	// Test-only credentials of the in-process fake store.
	accessKey = "sdn-e2e-access-key"
	secretKey = "sdn-e2e-secret-key-not-a-real-one"
	chunk     = 1 << 20
	tierPath  = "/api/v1/admin/storage/remote-tier"
)

var (
	failures []string
	t0       = time.Now()
	epoch0   = time.Date(2026, 12, 1, 0, 0, 0, 0, time.UTC)
)

func say(format string, args ...any) {
	fmt.Printf("[%6.1fs] %s\n", time.Since(t0).Seconds(), fmt.Sprintf(format, args...))
}

func check(name string, err error) bool {
	if err != nil {
		say("FAIL %s: %v", name, err)
		failures = append(failures, name)
		return false
	}
	say("PASS %s", name)
	return true
}

func main() {
	binaryPath := flag.String("binary", "", "node binary to boot")
	records := flag.Int("records", 33000, "synthetic OMM records in the first batch (plus the 25 real ones)")
	sample := flag.String("sample", "", "size-prefixed real $OMM sample (default: <repo>/sdn-js/spaceaware-ui/design-data/omm-sample-25.fb)")
	flag.Parse()
	if *binaryPath == "" {
		fmt.Fprintln(os.Stderr, "--binary is required")
		os.Exit(2)
	}
	if *sample == "" {
		wd, _ := os.Getwd()
		for dir := wd; dir != filepath.Dir(dir); dir = filepath.Dir(dir) {
			p := filepath.Join(dir, "sdn-js", "spaceaware-ui", "design-data", "omm-sample-25.fb")
			if _, err := os.Stat(p); err == nil {
				*sample = p
				break
			}
		}
	}
	ctx, cancel := signal.NotifyContext(context.Background(), os.Interrupt, syscall.SIGTERM)
	defer cancel()
	err := run(ctx, *binaryPath, *sample, *records)
	stopAll()
	if err != nil {
		say("FAIL %v", err)
		failures = append(failures, "run")
	}
	if len(failures) > 0 {
		fmt.Printf("REMOTE-TIER-E2E FAIL %d check(s): %s (%.1f s)\n", len(failures), strings.Join(failures, ", "), time.Since(t0).Seconds())
		os.Exit(1)
	}
	fmt.Printf("REMOTE-TIER-E2E PASS (%.1f s)\n", time.Since(t0).Seconds())
}

// ---------------------------------------------------------------------------
// records

func readSample(path string) ([][]byte, error) {
	if path == "" {
		return nil, errors.New("the real OMM sample (sdn-js/spaceaware-ui/design-data/omm-sample-25.fb) is not checked out")
	}
	data, err := os.ReadFile(path)
	if err != nil {
		return nil, err
	}
	var out [][]byte
	for off := 0; off < len(data); {
		if len(data)-off < 4 {
			return nil, fmt.Errorf("%s: truncated at %d", path, off)
		}
		n := int(binary.LittleEndian.Uint32(data[off:]))
		if off+4+n > len(data) {
			return nil, fmt.Errorf("%s: frame at %d overruns", path, off)
		}
		out = append(out, append([]byte(nil), data[off+4:off+4+n]...))
		off += 4 + n
	}
	return out, nil
}

// bare strips the size prefix the builders emit: the store keeps and
// serves the bare FlatBuffer (as the real sample's frames are).
func bare(rec []byte) []byte {
	if len(rec) >= 8 && int(binary.LittleEndian.Uint32(rec)) == len(rec)-4 {
		return rec[4:]
	}
	return rec
}

func synthOMM(norad int) []byte {
	at := epoch0.Add(time.Duration(norad%86400) * time.Second)
	return bare(sds.NewOMMBuilder().
		WithNoradCatID(uint32(norad)).
		WithObjectName(fmt.Sprintf("TIER-E2E-%07d", norad)).
		WithObjectID(fmt.Sprintf("2026-%03dA", norad%1000)).
		WithEpoch(at.Format(time.RFC3339)).
		WithEpochTimestamp(float64(at.Unix())).
		WithMeanMotion(15.0 + float64(norad%100)/100).
		WithEccentricity(float64(norad%997) / 1e5).
		WithInclination(float64(norad % 180)).
		WithRaOfAscNode(float64(norad % 360)).
		WithArgOfPericenter(float64((norad * 7) % 360)).
		WithMeanAnomaly(float64((norad * 13) % 360)).
		WithBStar(float64(norad%50) * 1e-5).
		Build())
}

func synthCAT(norad int) []byte {
	return bare(sds.NewCATBuilder().
		WithNoradCatID(uint32(norad)).
		WithObjectName(fmt.Sprintf("TIER-CAT-%05d", norad)).
		WithObjectID(fmt.Sprintf("2026-%03dB", norad%1000)).
		Build())
}

// ---------------------------------------------------------------------------
// nodes

type node struct {
	name, dir, base string
	cmd             *exec.Cmd
	exited          chan error
	remote          bool
	prefix          string
}

var started []*node

func stopAll() {
	for _, n := range started {
		n.stop()
	}
	if os.Getenv("REMOTE_TIER_E2E_KEEP") == "" {
		for _, n := range started {
			_ = os.RemoveAll(n.dir)
		}
	}
}

func freePort() (int, error) {
	l, err := net.Listen("tcp", "127.0.0.1:0")
	if err != nil {
		return 0, err
	}
	defer l.Close()
	return l.Addr().(*net.TCPAddr).Port, nil
}

func newNode(name string, remote bool, prefix string) (*node, error) {
	dir, err := os.MkdirTemp("", "remote-tier-e2e-"+name+"-")
	if err != nil {
		return nil, err
	}
	n := &node{name: name, dir: dir, remote: remote, prefix: prefix}
	started = append(started, n)
	home := filepath.Join(dir, "home")
	if err := os.MkdirAll(home, 0o700); err != nil {
		return nil, err
	}
	if userHome, err := os.UserHomeDir(); err == nil {
		aot := filepath.Join(userHome, "Library", "Caches", "flatsql-aot")
		if _, err := os.Stat(aot); err == nil {
			_ = os.MkdirAll(filepath.Join(home, "Library", "Caches"), 0o755)
			_ = os.Symlink(aot, filepath.Join(home, "Library", "Caches", "flatsql-aot"))
		}
	}
	return n, nil
}

func (n *node) root() string { return filepath.Join(n.dir, "store") }

// boot starts the node and waits for /api/v1/health.
func (n *node) boot(ctx context.Context, binaryPath, endpoint string) error {
	ports := make([]int, 3)
	for i := range ports {
		p, err := freePort()
		if err != nil {
			return err
		}
		ports[i] = p
	}
	lines := []string{
		"mode: full",
		"network:", "  listen:", "    - /ip4/127.0.0.1/tcp/0", "  bootstrap: []", "  edge_relays: []", "  enable_relay: false",
		"storage:", fmt.Sprintf("  path: %q", n.root()), "  max_size: 4GB",
	}
	if n.remote {
		lines = append(lines,
			"  remote:",
			fmt.Sprintf("    endpoint: %q", endpoint),
			fmt.Sprintf("    bucket: %q", bucket),
			fmt.Sprintf("    prefix: %q", n.prefix),
			fmt.Sprintf("    credential_lane: %q", credLane),
			"    lanes:", "      - \"fsql5/P/OMM/\"",
			fmt.Sprintf("    cache_bytes: %d", 2*chunk),
			fmt.Sprintf("    chunk_bytes: %d", chunk),
			"    fetch_wait: 2s",
			"    upload_every: 300ms",
			"    write_hold: 1s",
		)
	}
	home := filepath.Join(n.dir, "home")
	lines = append(lines,
		"peers:", "  strict_mode: false", "  enable_dht: false", "  enable_mdns: false",
		"admin:", "  enabled: true", fmt.Sprintf("  listen_addr: \"127.0.0.1:%d\"", ports[0]), "  require_auth: true", "  tls_mode: disabled",
		"  local_console: true", "  remote_requires_sealed: false",
		fmt.Sprintf("  ipfs_api_url: \"http://127.0.0.1:%d\"", ports[1]), fmt.Sprintf("  ipfs_gateway_url: \"http://127.0.0.1:%d\"", ports[2]),
		"publishing:", "  enabled: true",
		"flows:", "  mounts: []",
		"setup:", fmt.Sprintf("  data_path: %q", n.root()), "")
	config := filepath.Join(home, "config.yaml")
	if err := os.WriteFile(config, []byte(strings.Join(lines, "\n")), 0o644); err != nil {
		return err
	}
	logFile, err := os.OpenFile(filepath.Join(n.dir, "daemon.log"), os.O_CREATE|os.O_WRONLY|os.O_APPEND, 0o644)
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
	n.cmd = cmd
	n.base = fmt.Sprintf("http://127.0.0.1:%d", ports[0])
	n.exited = make(chan error, 1)
	go func() { n.exited <- cmd.Wait(); logFile.Close() }()
	start := time.Now()
	for time.Since(start) < 3*time.Minute {
		select {
		case err := <-n.exited:
			n.cmd = nil
			return fmt.Errorf("%s exited before health (%v): %s", n.name, err, n.logTail(10))
		case <-ctx.Done():
			return ctx.Err()
		case <-time.After(250 * time.Millisecond):
		}
		resp, err := http.Get(n.base + "/api/v1/health")
		if err == nil {
			resp.Body.Close()
			if resp.StatusCode == http.StatusOK {
				say("     %s booted (pid %d) in %.1f s", n.name, cmd.Process.Pid, time.Since(start).Seconds())
				return nil
			}
		}
	}
	return fmt.Errorf("%s: no health 200 within 3 min: %s", n.name, n.logTail(10))
}

func (n *node) logTail(k int) string {
	b, _ := os.ReadFile(filepath.Join(n.dir, "daemon.log"))
	lines := strings.Split(strings.TrimSpace(string(b)), "\n")
	if len(lines) > k {
		lines = lines[len(lines)-k:]
	}
	return strings.Join(lines, " | ")
}

// stop ends exactly the process group this harness started (SIGTERM, then
// SIGKILL after 30 s).
func (n *node) stop() {
	if n.cmd == nil || n.cmd.Process == nil {
		return
	}
	pgid := n.cmd.Process.Pid
	_ = syscall.Kill(-pgid, syscall.SIGTERM)
	select {
	case <-n.exited:
	case <-time.After(30 * time.Second):
		_ = syscall.Kill(-pgid, syscall.SIGKILL)
		<-n.exited
	}
	n.cmd = nil
}

// kill9 SIGKILLs the process group this harness started.
func (n *node) kill9() {
	if n.cmd == nil || n.cmd.Process == nil {
		return
	}
	_ = syscall.Kill(-n.cmd.Process.Pid, syscall.SIGKILL)
	<-n.exited
	n.cmd = nil
}

// ---------------------------------------------------------------------------
// wire

var httpClient = &http.Client{Timeout: 3 * time.Minute}

type answer struct {
	status int
	body   []byte
}

func (n *node) do(ctx context.Context, method, path, contentType string, body []byte) (answer, error) {
	req, err := http.NewRequestWithContext(ctx, method, n.base+path, bytes.NewReader(body))
	if err != nil {
		return answer{}, err
	}
	if contentType != "" {
		req.Header.Set("Content-Type", contentType)
	}
	req.Header.Set("X-Requested-With", "XMLHttpRequest")
	resp, err := httpClient.Do(req)
	if err != nil {
		return answer{}, err
	}
	defer resp.Body.Close()
	data, err := io.ReadAll(resp.Body)
	return answer{resp.StatusCode, data}, err
}

func frames(body []byte) ([][]byte, error) {
	var out [][]byte
	for off := 0; off < len(body); {
		if len(body)-off < 4 {
			return nil, fmt.Errorf("truncated prefix at byte %d", off)
		}
		n := int(binary.LittleEndian.Uint32(body[off:]))
		if off+4+n > len(body) {
			return nil, fmt.Errorf("frame at byte %d overruns the body", off)
		}
		out = append(out, body[off+4:off+4+n])
		off += 4 + n
	}
	return out, nil
}

func clip(b []byte) string {
	if len(b) > 300 {
		b = b[:300]
	}
	return string(b)
}

// putCredential stores the lane's credential through the node's admin API
// (the only way credentials reach the tier).
func (n *node) putCredential(ctx context.Context) error {
	body := fmt.Sprintf(`{"username":%q,"secret":%q}`, accessKey, secretKey)
	a, err := n.do(ctx, http.MethodPut, "/api/v1/admin/credentials/"+credLane, "application/json", []byte(body))
	if err != nil {
		return err
	}
	if a.status/100 != 2 {
		return fmt.Errorf("PUT credential: HTTP %d %s", a.status, clip(a.body))
	}
	return nil
}

func (n *node) publish(ctx context.Context, schema, lane, batchID string, recs [][]byte) error {
	var body bytes.Buffer
	for _, rec := range recs {
		var prefix [4]byte
		binary.LittleEndian.PutUint32(prefix[:], uint32(len(rec)))
		body.Write(prefix[:])
		body.Write(rec)
	}
	path := "/api/v1/data/publish/batch/" + schema + "?" + url.Values{
		"provider_id": {provider}, "source_name": {lane}, "batch_id": {batchID}}.Encode()
	a, err := n.do(ctx, http.MethodPost, path, "application/octet-stream", body.Bytes())
	if err != nil {
		return err
	}
	if a.status/100 != 2 {
		return fmt.Errorf("publish %s %s: HTTP %d %s", schema, batchID, a.status, clip(a.body))
	}
	return nil
}

func queryFrame(schema, lane, cursor string) []byte {
	b := flatbuffers.NewBuilder(256)
	s, p, l := b.CreateString(schema), b.CreateString(provider), b.CreateString(lane)
	var c flatbuffers.UOffsetT
	if cursor != "" {
		c = b.CreateString(cursor)
	}
	QRP.QRPStart(b)
	QRP.QRPAddKIND(b, QRP.EnumValuesqrpKind["Request"])
	QRP.QRPAddSCHEMA_NAME(b, s)
	QRP.QRPAddPROVIDER_ID(b, p)
	QRP.QRPAddSOURCE_NAME(b, l)
	QRP.QRPAddPAGE(b, 1)
	QRP.QRPAddLIMIT(b, 20000)
	if c != 0 {
		QRP.QRPAddCURSOR(b, c)
	}
	QRP.FinishSizePrefixedQRPBuffer(b, QRP.QRPEnd(b))
	return b.FinishedBytes()
}

// refusal is a $QRP error answer.
type refusal struct {
	status int
	code   string
	msg    string
}

func (r *refusal) Error() string { return fmt.Sprintf("HTTP %d %s: %s", r.status, r.code, r.msg) }

// queryAll reads the lane through /api/v1/data/query, following NEXT_CURSOR.
func (n *node) queryAll(ctx context.Context, schema, lane string) ([][]byte, error) {
	var out [][]byte
	cursor := ""
	for page := 0; page < 100; page++ {
		a, err := n.do(ctx, http.MethodPost, "/api/v1/data/query", streamType, queryFrame(schema, lane, cursor))
		if err != nil {
			return nil, err
		}
		fs, ferr := frames(a.body)
		if a.status != http.StatusOK {
			r := &refusal{status: a.status}
			if ferr == nil && len(fs) == 1 && len(fs[0]) >= 8 && string(fs[0][4:8]) == "$QRP" {
				q := QRP.GetRootAsQRP(fs[0], 0)
				r.code, r.msg = string(q.ERROR_CODE()), string(q.MESSAGE())
			} else {
				r.msg = clip(a.body)
			}
			return nil, r
		}
		if ferr != nil {
			return nil, ferr
		}
		next := ""
		for k := 0; k < len(fs); {
			if len(fs[k]) < 8 || string(fs[k][4:8]) != "$QRP" {
				return nil, fmt.Errorf("frame %d is not a $QRP header", k)
			}
			h := QRP.GetRootAsQRP(fs[k], 0)
			cnt := int(h.RECORD_COUNT())
			if c := string(h.NEXT_CURSOR()); c != "" {
				next = c
			}
			k++
			if k+cnt > len(fs) {
				return nil, fmt.Errorf("run declares %d records, %d frames remain", cnt, len(fs)-k)
			}
			for _, r := range fs[k : k+cnt] {
				out = append(out, append([]byte(nil), r...))
			}
			k += cnt
		}
		if next == "" {
			return out, nil
		}
		cursor = next
	}
	return nil, errors.New("query did not end within 100 pages")
}

// table GETs or POSTs one $QRP table and returns its first row by column.
func (n *node) table(ctx context.Context, method, path string) (map[string]any, int, error) {
	a, err := n.do(ctx, method, path, "", nil)
	if err != nil {
		return nil, 0, err
	}
	fs, err := frames(a.body)
	if err != nil || len(fs) != 1 || len(fs[0]) < 8 || string(fs[0][4:8]) != "$QRP" {
		return nil, a.status, fmt.Errorf("HTTP %d: not one $QRP frame: %s", a.status, clip(a.body))
	}
	q := QRP.GetRootAsQRP(fs[0], 0)
	if QRP.EnumNamesqrpKind[q.KIND()] == "Error" {
		return nil, a.status, &refusal{status: a.status, code: string(q.ERROR_CODE()), msg: string(q.MESSAGE())}
	}
	out := map[string]any{}
	if q.ROWSLength() == 0 {
		return out, a.status, nil
	}
	var row QRP.QRPRow
	var col QRP.QRPColumn
	var v QRP.QRPValue
	q.ROWS(&row, 0)
	for i := 0; i < q.COLUMNSLength() && i < row.CELLSLength(); i++ {
		q.COLUMNS(&col, i)
		row.CELLS(&v, i)
		name := string(col.NAME())
		switch v.KIND() {
		case 1:
			out[name] = v.BOOL_VALUE()
		case 2:
			out[name] = v.INT_VALUE()
		case 3:
			out[name] = v.FLOAT_VALUE()
		case 4:
			out[name] = string(v.TEXT_VALUE())
		}
	}
	return out, a.status, nil
}

func (n *node) health(ctx context.Context) (map[string]any, error) {
	h, _, err := n.table(ctx, http.MethodGet, tierPath)
	return h, err
}

func i64(h map[string]any, k string) int64 {
	v, _ := h[k].(int64)
	return v
}

func str(h map[string]any, k string) string {
	v, _ := h[k].(string)
	return v
}

// waitHealth polls the tier's health until ok holds.
func (n *node) waitHealth(ctx context.Context, what string, limit time.Duration, ok func(map[string]any) bool) (map[string]any, error) {
	deadline := time.Now().Add(limit)
	var last map[string]any
	for {
		h, err := n.health(ctx)
		if err == nil {
			last = h
			if ok(h) {
				return h, nil
			}
		}
		if time.Now().After(deadline) {
			return last, fmt.Errorf("%s: not within %s (last %v, err %v)", what, limit, brief(last), err)
		}
		select {
		case <-ctx.Done():
			return last, ctx.Err()
		case <-time.After(150 * time.Millisecond):
		}
	}
}

func brief(h map[string]any) string {
	if h == nil {
		return "none"
	}
	keys := []string{"writer", "refused_by", "lease_error", "lag_bytes", "synced_bytes", "replicated_bytes", "evicted_bytes", "resident_bytes", "misses", "refused_reads", "fetched", "last_error"}
	var parts []string
	for _, k := range keys {
		if v, ok := h[k]; ok && v != "" && v != int64(0) {
			parts = append(parts, fmt.Sprintf("%s=%v", k, v))
		}
	}
	return strings.Join(parts, " ")
}

func sameRecords(got, want [][]byte) error {
	if len(got) != len(want) {
		return fmt.Errorf("%d records, want %d", len(got), len(want))
	}
	for i := range got {
		if !bytes.Equal(got[i], want[i]) {
			return fmt.Errorf("record %d differs (%d bytes, want %d)", i, len(got[i]), len(want[i]))
		}
	}
	return nil
}

// ---------------------------------------------------------------------------
// the run

func run(ctx context.Context, binaryPath, samplePath string, synth int) error {
	real, err := readSample(samplePath)
	if err != nil {
		return err
	}
	fake, err := fakes3.Start(bucket, accessKey, secretKey, region)
	if err != nil {
		return err
	}
	defer fake.Close()
	say("fake S3 at %s; %d real OMM records from %s", fake.URL(), len(real), filepath.Base(samplePath))

	// Three nodes boot at once: A holds the tier, B shares its prefix, C has
	// no storage.remote.
	a, err := newNode("node-a", true, "e2e/node-a")
	if err != nil {
		return err
	}
	b, err := newNode("node-b", true, "e2e/node-a")
	if err != nil {
		return err
	}
	c, err := newNode("node-c", false, "")
	if err != nil {
		return err
	}
	errs := make(chan error, 3)
	for _, n := range []*node{a, b, c} {
		go func(n *node) { errs <- n.boot(ctx, binaryPath, fake.URL()) }(n)
	}
	for range 3 {
		if err := <-errs; err != nil {
			return err
		}
	}
	h, err := a.health(ctx)
	if !check("tier route present; no credential yet: the node runs, the tier waits", func() error {
		if err != nil {
			return err
		}
		if str(h, "writer") == "held" {
			return fmt.Errorf("writer lease held without a credential")
		}
		return nil
	}()) {
		return errors.New("no tier on this binary")
	}
	if err := a.putCredential(ctx); err != nil {
		return err
	}
	if _, err := a.waitHealth(ctx, "writer lease", 20*time.Second, func(h map[string]any) bool { return str(h, "writer") == "held" }); !check("credential from the node's credential store; writer lease held", err) {
		return err
	}

	// (e) a second node on the same prefix.
	if err := b.putCredential(ctx); err != nil {
		return err
	}
	hb, err := b.waitHealth(ctx, "refusal", 20*time.Second, func(h map[string]any) bool { return str(h, "writer") == "refused" })
	check("(e) a second node on the same prefix is refused as writer", func() error {
		if err != nil {
			return err
		}
		if i64(hb, "puts") != 0 {
			return fmt.Errorf("the refused node made %d PUT(s)", i64(hb, "puts"))
		}
		say("     node-b: refused by %s", str(hb, "refused_by"))
		return nil
	}())
	b.stop()

	var cats [][]byte
	for i := 1; i <= 200; i++ {
		cats = append(cats, synthCAT(i))
	}
	var batch2 [][]byte
	for i := 0; i < 2000; i++ {
		batch2 = append(batch2, synthOMM(200000+i))
	}

	// (g) no storage.remote.
	cerr := c.publish(ctx, "OMM.fbs", ommLane, "c1", batch2)
	if cerr == nil {
		cerr = c.publish(ctx, "CAT.fbs", catLane, "c-cat", cats)
	}
	var gotC [][]byte
	if cerr == nil {
		gotC, cerr = c.queryAll(ctx, "OMM.fbs", ommLane)
	}
	_, st, herr := c.table(ctx, http.MethodGet, tierPath)
	// C stops while A works; its files are checked once it has exited.
	cStopped := make(chan struct{})
	go func() { c.stop(); close(cStopped) }()
	var gResult func() error
	checkG := func() {
		<-cStopped
		check("(g) without storage.remote: no tier route, no tier state, no holes, no tier activity", gResult())
	}
	gResult = func() error {
		if cerr != nil {
			return cerr
		}
		if err := sameRecords(gotC, batch2); err != nil {
			return err
		}
		if st != http.StatusNotFound {
			return fmt.Errorf("%s answered HTTP %d (%v), want 404", tierPath, st, herr)
		}
		if _, err := os.Stat(filepath.Join(c.root(), "remote-tier")); !errors.Is(err, os.ErrNotExist) {
			return fmt.Errorf("remote-tier state exists (%v)", err)
		}
		if n := holeBytes(filesUnder(filepath.Join(c.root(), "fsql5"), func(string) bool { return true })); n != 0 {
			return fmt.Errorf("%d bytes of holes", n)
		}
		if logb, _ := os.ReadFile(filepath.Join(c.dir, "daemon.log")); bytes.Contains(logb, []byte("remote tier")) {
			return errors.New("the log mentions the remote tier")
		}
		return nil
	}

	// The unrouted lane on A.
	if err := a.publish(ctx, "CAT.fbs", catLane, "cat-1", cats); err != nil {
		return err
	}

	// (a) batch 1: the real records, then synthetic bulk, 4096 per publish.
	var want [][]byte
	batch1 := append([][]byte(nil), real...)
	for i := 0; i < synth; i++ {
		batch1 = append(batch1, synthOMM(100000+i))
	}
	type cost struct {
		recs           int
		puts, putBytes int64
	}
	var costs []cost
	pubStart := time.Now()
	for i, k := 0, 0; i < len(batch1); i, k = i+4096, k+1 {
		end := min(i+4096, len(batch1))
		p0, pb0 := fake.Puts.Load(), fake.PutBytes.Load()
		if err := a.publish(ctx, "OMM.fbs", ommLane, fmt.Sprintf("b1-%02d", k), batch1[i:end]); err != nil {
			return err
		}
		want = append(want, batch1[i:end]...)
		if _, err := a.waitHealth(ctx, "replicated", 30*time.Second, func(h map[string]any) bool {
			return i64(h, "lag_bytes") == 0 && i64(h, "synced_bytes") > 0
		}); err != nil {
			return err
		}
		costs = append(costs, cost{end - i, fake.Puts.Load() - p0, fake.PutBytes.Load() - pb0})
	}
	var totPuts, totBytes int64
	for _, c := range costs {
		totPuts += c.puts
		totBytes += c.putBytes
	}
	say("     batch 1: %d records in %d publishes, stored and replicated in %.1f s; %d PUTs %d bytes (%.1f PUTs, %.0f bytes per publish of <=4096 records)",
		len(batch1), len(costs), time.Since(pubStart).Seconds(), totPuts, totBytes, float64(totPuts)/float64(len(costs)), float64(totBytes)/float64(len(costs)))
	for i, c := range costs {
		say("       publish %d: %d records -> %d PUTs, %d bytes", i, c.recs, c.puts, c.putBytes)
	}
	if !check("routed lane on disk", func() error {
		if len(ommFiles(a.root())) == 0 {
			return fmt.Errorf("no .fsdata under %s/fsql5/P/OMM/ (tree: %s)", a.root(), tree(a.root()))
		}
		return nil
	}()) {
		return errors.New("lane layout")
	}
	hEv, err := a.waitHealth(ctx, "eviction", 30*time.Second, func(h map[string]any) bool { return i64(h, "evicted_bytes") > 0 })
	check("chunks evicted to the cache budget, held only remotely", err)
	say("     health: %s", brief(hEv))
	h0, _ := a.health(ctx)
	q0 := time.Now()
	got, err := a.queryAll(ctx, "OMM.fbs", ommLane)
	qd := time.Since(q0)
	h1, _ := a.health(ctx)
	check("(a) every record reads back byte-identical, evicted chunks fetched", func() error {
		if err != nil {
			return err
		}
		if err := sameRecords(got, want); err != nil {
			return err
		}
		if i64(h1, "fetched") <= i64(h0, "fetched") {
			return fmt.Errorf("no chunk was fetched (fetched %d -> %d)", i64(h0, "fetched"), i64(h1, "fetched"))
		}
		say("     %d records in %.2f s; %d chunk(s) fetched", len(got), qd.Seconds(), i64(h1, "fetched")-i64(h0, "fetched"))
		return nil
	}())
	checkG()

	// Cold-read cost at 0, 50 ms and 200 ms of store latency.
	for _, lat := range []time.Duration{0, 50 * time.Millisecond, 200 * time.Millisecond} {
		if _, err := a.waitHealth(ctx, "re-eviction", 30*time.Second, func(h map[string]any) bool { return i64(h, "evicted_bytes") > 0 }); err != nil {
			check(fmt.Sprintf("cold read at %s", lat), err)
			continue
		}
		fake.SetFaults(fakes3.Faults{Latency: lat, OnlyGets: true})
		hb, _ := a.health(ctx)
		s := time.Now()
		got, err := a.queryAll(ctx, "OMM.fbs", ommLane)
		d := time.Since(s)
		ha, _ := a.health(ctx)
		fake.SetFaults(fakes3.Faults{})
		fetched := i64(ha, "fetched") - i64(hb, "fetched")
		waits := 0.0
		if w, ok := ha["wait_seconds"].(float64); ok {
			if w0, ok := hb["wait_seconds"].(float64); ok {
				waits = w - w0
			}
		}
		check(fmt.Sprintf("cold read at %s store latency", lat), func() error {
			if err != nil {
				return err
			}
			if err := sameRecords(got, want); err != nil {
				return err
			}
			per := 0.0
			if fetched > 0 {
				per = waits / float64(fetched) * 1000
			}
			say("     latency %s: full read %.2f s, %d chunk(s) fetched, readers parked %.2f s in all (%.0f ms per fetched chunk)", lat, d.Seconds(), fetched, waits, per)
			return nil
		}())
	}

	// (d) the store unreachable.
	if _, err := a.waitHealth(ctx, "re-eviction", 30*time.Second, func(h map[string]any) bool { return i64(h, "evicted_bytes") > 0 }); err != nil {
		return err
	}
	fake.SetFaults(fakes3.Faults{Down: true})
	s := time.Now()
	_, err = a.queryAll(ctx, "OMM.fbs", ommLane)
	d := time.Since(s)
	check("(d) cold read with the store unreachable: typed refusal within a bounded wait", func() error {
		var r *refusal
		if !errors.As(err, &r) {
			return fmt.Errorf("want a $QRP refusal, got %v", err)
		}
		if r.status != http.StatusServiceUnavailable || r.code != remotepages_code {
			return fmt.Errorf("refusal %v, want 503 %s", r, remotepages_code)
		}
		if d > 15*time.Second {
			return fmt.Errorf("refused after %.1f s", d.Seconds())
		}
		say("     refused in %.2f s: %s", d.Seconds(), r.code)
		return nil
	}())
	gotCats, err := a.queryAll(ctx, "CAT.fbs", catLane)
	check("(d) an unrouted lane answers while the store is unreachable", func() error {
		if err != nil {
			return err
		}
		return sameRecords(gotCats, cats)
	}())
	err = a.publish(ctx, "OMM.fbs", ommLane, "b2", batch2)
	hLag, lagErr := a.waitHealth(ctx, "lag", 10*time.Second, func(h map[string]any) bool { return i64(h, "lag_bytes") > 0 })
	check("(d) publishing continues with the store unreachable; the lag is reported", func() error {
		if err != nil {
			return err
		}
		if lagErr != nil {
			return lagErr
		}
		say("     lag %d bytes over %.1f s", i64(hLag, "lag_bytes"), hLag["lag_seconds"])
		return nil
	}())
	want = append(want, batch2...)
	fake.SetFaults(fakes3.Faults{})
	_, err = a.waitHealth(ctx, "catch-up", 30*time.Second, func(h map[string]any) bool { return i64(h, "lag_bytes") == 0 })
	check("(d) the lag drains once the store answers", err)
	got, err = a.queryAll(ctx, "OMM.fbs", ommLane)
	check("(d) every record reads back after the outage", func() error {
		if err != nil {
			return err
		}
		return sameRecords(got, want)
	}())

	// (c) kill -9 during an upload.
	fake.SetFaults(fakes3.Faults{Latency: 400 * time.Millisecond, OnlyPuts: true})
	var batch3 [][]byte
	for i := 0; i < 8192; i++ {
		batch3 = append(batch3, synthOMM(300000+i))
	}
	p0 := fake.Puts.Load()
	if err := a.publish(ctx, "OMM.fbs", ommLane, "b3", batch3); err != nil {
		return err
	}
	want = append(want, batch3...)
	deadline := time.Now().Add(20 * time.Second)
	for fake.Puts.Load() == p0 && time.Now().Before(deadline) {
		time.Sleep(20 * time.Millisecond)
	}
	hk, _ := a.health(ctx)
	a.kill9()
	fake.SetFaults(fakes3.Faults{})
	say("     killed node-a with %d PUT(s) of batch 3 landed; lag was %d bytes", fake.Puts.Load()-p0, i64(hk, "lag_bytes"))
	if err := a.boot(ctx, binaryPath, fake.URL()); err != nil {
		return err
	}
	_, err = a.waitHealth(ctx, "catch-up after kill -9", 40*time.Second, func(h map[string]any) bool {
		return str(h, "writer") == "held" && i64(h, "lag_bytes") == 0
	})
	check("(c) restart after kill -9: lease retaken, replication caught up", err)
	got, err = a.queryAll(ctx, "OMM.fbs", ommLane)
	check("(c) every acknowledged record, nothing else, byte-identical", func() error {
		if err != nil {
			return err
		}
		return sameRecords(got, want)
	}())
	// The upload the kill cut short left its chunk object behind; the
	// first caught-up pass collects it.
	var v map[string]any
	for end := time.Now().Add(10 * time.Second); ; {
		v, _, err = a.table(ctx, http.MethodPost, tierPath+"/verify")
		if err != nil || i64(v, "orphans") == 0 || time.Now().After(end) {
			break
		}
		time.Sleep(300 * time.Millisecond)
	}
	check("(c) store-tier verify: the remote copy matches the local files, no orphan left", func() error {
		if err != nil {
			return err
		}
		if i64(v, "mismatches") != 0 {
			return fmt.Errorf("%d mismatch(es): %s", i64(v, "mismatches"), str(v, "detail"))
		}
		if i64(v, "orphans") != 0 {
			return fmt.Errorf("%d orphan object(s)", i64(v, "orphans"))
		}
		say("     verify: %d files, %d chunks, 0 orphans", i64(v, "files"), i64(v, "chunks"))
		return nil
	}())

	// (b) + (d) at boot: cutover, stop, boot with the store unreachable,
	// then read everything back from the store.
	co, _, err := a.table(ctx, http.MethodPost, tierPath+"/cutover")
	check("store-tier cutover", func() error {
		if err != nil {
			return err
		}
		if ok, _ := co["ok"].(bool); !ok {
			return fmt.Errorf("cutover: %s", str(co, "detail"))
		}
		say("     cutover: %d bytes held only remotely", i64(co, "evicted_bytes"))
		return nil
	}())
	a.stop()
	holes := holeBytes(ommFiles(a.root()))
	say("     %d bytes of the routed files are holes (the emptied cache)", holes)
	if err := a.boot(ctx, binaryPath, fake.URL()); err != nil {
		return err
	}
	hb0, _ := a.health(ctx)
	got, err = a.queryAll(ctx, "OMM.fbs", ommLane)
	hb1, _ := a.health(ctx)
	check("(b) after cutover and restart every record reads back byte-identical from the store", func() error {
		if err != nil {
			return err
		}
		if err := sameRecords(got, want); err != nil {
			return err
		}
		if holes == 0 {
			return errors.New("the local cache was not emptied (no holes)")
		}
		say("     %d chunk(s) fetched at boot, %d by the read", i64(hb0, "fetched"), i64(hb1, "fetched")-i64(hb0, "fetched"))
		return nil
	}())
	if _, err := a.waitHealth(ctx, "re-eviction", 30*time.Second, func(h map[string]any) bool { return i64(h, "evicted_bytes") > 0 }); err != nil {
		return err
	}
	a.kill9()

	// (d) boot with the store unreachable, after a crash. Its open reads the
	// chunks the last boot read, which the tier kept local.
	fake.SetFaults(fakes3.Faults{Down: true})
	err = a.boot(ctx, binaryPath, fake.URL())
	if !check("(d) after kill -9 the node boots with the store unreachable", err) {
		return err
	}
	gotCats, err = a.queryAll(ctx, "CAT.fbs", catLane)
	check("(d) the unrouted lane answers after that boot", func() error {
		if err != nil {
			return err
		}
		return sameRecords(gotCats, cats)
	}())
	_, err = a.queryAll(ctx, "OMM.fbs", ommLane)
	var r *refusal
	check("(d) the routed lane refuses, typed, while the store is unreachable", func() error {
		if !errors.As(err, &r) || r.code != remotepages_code {
			return fmt.Errorf("want %s, got %v", remotepages_code, err)
		}
		return nil
	}())
	fake.SetFaults(fakes3.Faults{})
	got, err = a.queryAll(ctx, "OMM.fbs", ommLane)
	check("(d) once the store answers every record reads back", func() error {
		if err != nil {
			return err
		}
		return sameRecords(got, want)
	}())
	hz, _ := a.health(ctx)
	say("     %s", brief(hz))
	a.stop()

	// (f) the unrouted lane: no holes, no objects.
	check("(f) the unrouted lane's files are untouched by the tier", func() error {
		catFiles := filesUnder(filepath.Join(a.root(), "fsql5", "P"), func(p string) bool { return !strings.Contains(p, "/OMM/") })
		if len(catFiles) == 0 {
			return fmt.Errorf("no unrouted stream files (tree: %s)", tree(a.root()))
		}
		if n := holeBytes(catFiles); n != 0 {
			return fmt.Errorf("%d bytes of holes in unrouted files", n)
		}
		for _, k := range fake.Keys("") {
			if !strings.Contains(k, "/OMM/") && strings.Contains(k, "/f/") {
				return fmt.Errorf("object %s is not a routed file's", k)
			}
		}
		say("     %d unrouted stream file(s), no holes, no objects", len(catFiles))
		return nil
	}())
	say("     fake S3 totals: %d PUTs (%d bytes), %d GETs (%d bytes), %d DELETEs, %d LISTs, %d bad signatures, %d faulted; %d objects, %d bytes stored",
		fake.Puts.Load(), fake.PutBytes.Load(), fake.Gets.Load(), fake.GetBytes.Load(), fake.Deletes.Load(), fake.Lists.Load(),
		fake.BadSignatures.Load(), fake.Faulted.Load(), len(fake.Keys("")), fake.Bytes(""))
	if fake.BadSignatures.Load() != 0 {
		check("every request signed (SigV4)", fmt.Errorf("%d bad signature(s)", fake.BadSignatures.Load()))
	}
	return nil
}

// remotepages_code is api.RemoteTierUnavailableCode.
const remotepages_code = "remote_tier_unavailable"

func ommFiles(root string) []string {
	return filesUnder(filepath.Join(root, "fsql5", "P", "OMM"), func(string) bool { return true })
}

func filesUnder(dir string, keep func(string) bool) []string {
	var out []string
	_ = filepath.WalkDir(dir, func(p string, d fs.DirEntry, err error) error {
		if err == nil && d.Type().IsRegular() && strings.HasSuffix(p, ".fsdata") && keep(p) {
			out = append(out, p)
		}
		return nil
	})
	sort.Strings(out)
	return out
}

func tree(root string) string {
	var out []string
	_ = filepath.WalkDir(root, func(p string, d fs.DirEntry, err error) error {
		if err == nil && len(out) < 40 {
			rel, _ := filepath.Rel(root, p)
			out = append(out, rel)
		}
		return nil
	})
	return strings.Join(out, ",")
}

// holeBytes sums the bytes of the files that are not allocated.
func holeBytes(files []string) int64 {
	var n int64
	for _, p := range files {
		fi, err := os.Stat(p)
		if err != nil {
			continue
		}
		st, ok := fi.Sys().(*syscall.Stat_t)
		if !ok {
			continue
		}
		if alloc := int64(st.Blocks) * 512; alloc < fi.Size() {
			// Allocation rounds up to blocks; only a shortfall beyond the
			// last block is a hole.
			if fi.Size()-alloc > 4096 {
				n += fi.Size() - alloc
			}
		}
	}
	return n
}
