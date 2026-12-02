package storage

import (
	"bytes"
	"context"
	"encoding/binary"
	"fmt"
	"hash/crc32"
	"os"
	"path/filepath"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"github.com/spacedatanetwork/sdn-server/internal/sds"
	"github.com/spacedatanetwork/sdn-server/internal/storage/format4"
	"github.com/spacedatanetwork/sdn-server/internal/storage/format4/marker"
)

// reservedRegistrationSchemas are the standards whose file identifiers format
// 5 reserves for its own frames ($FMB, $FCK, $FSG). Format 4 registered them
// like every other standard, and the format-4 to format-5 conversion keeps
// their registrations in the type catalog.
var reservedRegistrationSchemas = []string{"FSG.fbs", "FCK.fbs", "FMB.fbs"}

var reservedTestCRC = crc32.MakeTable(crc32.Castagnoli)

// catalogNames lists fsql5/T/TYPES (records [u32 crc32c(name)][u16 len][name]).
func catalogNames(t *testing.T, root string) []string {
	t.Helper()
	b, err := os.ReadFile(filepath.Join(root, marker.Dir, "T", "TYPES"))
	if err != nil {
		t.Fatal(err)
	}
	var names []string
	for at := 0; len(b)-at >= 6; {
		n := int(binary.LittleEndian.Uint16(b[at+4:]))
		if len(b)-at-6 < n || crc32.Checksum(b[at+6:at+6+n], reservedTestCRC) != binary.LittleEndian.Uint32(b[at:]) {
			break
		}
		names = append(names, string(b[at+6:at+6+n]))
		at += 6 + n
	}
	return names
}

// plantReservedRegistrations gives the store what a converted host-01 store
// holds: a bounded format-4 registration of FSG, FCK and FMB (the .spec the
// engine wrote, a TLV then its crc32c) listed in the type catalog, with no
// index and no feed. Names already listed are left as they are.
func plantReservedRegistrations(t *testing.T, root string, v *sds.Validator) {
	t.Helper()
	listed := map[string]bool{}
	for _, name := range catalogNames(t, root) {
		listed[name] = true
	}
	tdir := filepath.Join(root, marker.Dir, "T")
	f, err := os.OpenFile(filepath.Join(tdir, "TYPES"), os.O_APPEND|os.O_WRONLY, 0)
	if err != nil {
		t.Fatal(err)
	}
	defer f.Close()
	for _, schema := range reservedRegistrationSchemas {
		typ := schema[:3]
		if listed[typ] {
			continue
		}
		var tlv []byte
		if spec, err := format4.TypeSpecFor(schema); err == nil {
			spec.UnlimitedVisibility, spec.A18Bound = false, 10_000
			tlv = spec.Encode()
		} else {
			id, _ := v.FileIdentifier(schema)
			tlv = binary.LittleEndian.AppendUint16(nil, 1)
			tlv = binary.LittleEndian.AppendUint32(tlv, uint32(len(schema)))
			tlv = append(tlv, schema...)
			tlv = binary.LittleEndian.AppendUint16(tlv, 2)
			tlv = binary.LittleEndian.AppendUint32(tlv, 4)
			tlv = append(tlv, id...)
		}
		file := binary.LittleEndian.AppendUint16(bytes.Clone(tlv), 0xFFFF)
		file = binary.LittleEndian.AppendUint32(file, 4)
		file = binary.LittleEndian.AppendUint32(file, crc32.Checksum(tlv, reservedTestCRC))
		if err := os.WriteFile(filepath.Join(tdir, typ+".spec"), file, 0o600); err != nil {
			t.Fatal(err)
		}
		rec := binary.LittleEndian.AppendUint32(nil, crc32.Checksum([]byte(typ), reservedTestCRC))
		rec = binary.LittleEndian.AppendUint16(rec, uint16(len(typ)))
		if _, err := f.Write(append(rec, typ...)); err != nil {
			t.Fatal(err)
		}
	}
	if err := f.Sync(); err != nil {
		t.Fatal(err)
	}
}

// Stack #1563: v1.1.22 started on host-01's converted layout-1 store,
// promoted it to layout 2 at its first registration, was stopped about 30 s
// after ready while start-up writes were still running, and never started
// again: init answered P4_E_CORRUPT. The catalog still listed the reserved
// FSG, FCK and FMB registrations the format-4 conversion kept; a layout-1
// init passes over a spec it refuses, a layout-2 init refuses the store at
// it. This runs that day on a small store: a converted layout-1 store,
// the first start (promotion), writes, a stop while they run, the second
// start.
func TestFormat4PromotedConvertedStoreStartsAfterStopUnderLoad(t *testing.T) {
	onFormat4Engine(t, func(t *testing.T) {
		ctx := context.Background()
		wasm := format4TestWasm(t)
		v, err := sds.NewValidator(nil)
		if err != nil {
			t.Fatal(err)
		}
		root := t.TempDir()

		// The store before v1.1.22: layout 1, bounded registrations, and
		// the reserved registrations a conversion kept.
		e, err := format4.Open(ctx, format4.Options{DataRoot: root, Create: format4.CreateFresh,
			Wasm: wasm, CompileOnMiss: true, AOTCacheDir: format4SharedAOTDir(t, wasm)})
		if err != nil {
			t.Fatal(err)
		}
		omm, err := format4.TypeSpecFor("OMM.fbs")
		if err != nil {
			t.Fatal(err)
		}
		omm.UnlimitedVisibility, omm.A18Bound = false, 10_000
		if err := e.RegisterType(omm); err != nil {
			t.Fatal(err)
		}
		if err := e.Close(ctx); err != nil {
			t.Fatal(err)
		}
		plantReservedRegistrations(t, root, v)
		if m, err := marker.Read(root); err != nil || m.Layout != 1 {
			t.Fatalf("the store before the first start: layout %d, %v; want layout 1", m.Layout, err)
		}

		// First start: every registration is unlimited, so the store is
		// promoted to layout 2.
		s := openFormat4ForTest(t, root)
		if m, err := marker.Read(root); err != nil || m.Layout != 2 {
			s.Close()
			t.Fatalf("after the first start: layout %d, %v; want the promotion to layout 2", m.Layout, err)
		}

		// Writes, and the stop while they run.
		base := time.Date(2026, 12, 2, 3, 45, 0, 0, time.UTC)
		var (
			next  atomic.Uint32
			mu    sync.Mutex
			acked []string
			wg    sync.WaitGroup
		)
		stop := make(chan struct{})
		for w := 0; w < 4; w++ {
			wg.Add(1)
			go func() {
				defer wg.Done()
				for {
					select {
					case <-stop:
						return
					default:
					}
					batch := make([][]byte, 32)
					for i := range batch {
						n := next.Add(1)
						batch[i] = f2TestOMM(200000+n, base.Add(time.Duration(n)*time.Second), fmt.Sprintf("LOAD-%d", n))
					}
					if k, err := s.StoreBatch("OMM.fbs", batch, "peer-load", nil); err != nil {
						return
					} else if k == len(batch) {
						mu.Lock()
						for _, r := range batch {
							acked = append(acked, ComputeCID(r))
						}
						mu.Unlock()
					}
				}
			}()
		}
		for deadline := time.Now().Add(30 * time.Second); ; time.Sleep(10 * time.Millisecond) {
			mu.Lock()
			n := len(acked)
			mu.Unlock()
			if n >= 512 {
				break
			}
			if time.Now().After(deadline) {
				close(stop)
				wg.Wait()
				s.Close()
				t.Fatalf("the load stored %d records in 30 s", n)
			}
		}
		stopped := time.Now()
		closeErr := s.Close()
		close(stop)
		wg.Wait()
		t.Logf("stop under load: Close took %s (%v); %d records acknowledged, %d written in all",
			time.Since(stopped).Round(time.Millisecond), closeErr, len(acked), next.Load())

		// The store a v1.1.22 start leaves: layout 2 with the reserved
		// registrations still listed (a build with the fix took them out at
		// the first start; this puts them back).
		plantReservedRegistrations(t, root, v)

		// Second start.
		t.Setenv(format4.FormatEnv, "4")
		s2, err := NewFlatSQLStore(root, v)
		if err != nil {
			t.Fatalf("the second start after the layout-2 promotion: %v", err)
		}
		defer s2.Close()
		for _, name := range catalogNames(t, root) {
			for _, schema := range reservedRegistrationSchemas {
				if name == schema[:3] {
					t.Fatalf("the type catalog still lists the reserved registration %s", name)
				}
			}
		}
		for _, cid := range acked {
			if _, err := s2.Get("OMM.fbs", cid); err != nil {
				t.Fatalf("an acknowledged record is gone after the restart: %s: %v", cid, err)
			}
		}
	})
}
