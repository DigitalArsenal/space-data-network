//go:build !windows && !wasmedge_unpatched

package wasmrt

import (
	"bytes"
	"fmt"
	"os"
	"os/exec"
	"reflect"
	"runtime"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"github.com/second-state/WasmEdge-go/wasmedge"
)

// Minimal valid Wasm modules for the #1568 AOT load/delete + OOB trap E2E.
//
// addWasm:
//
//	(module
//	  (memory 1)
//	  (func (export "add") (param i32 i32) (result i32)
//	    local.get 0
//	    local.get 1
//	    i32.add))
var faultE2EAddWasm = []byte{
	0x00, 0x61, 0x73, 0x6d, 0x01, 0x00, 0x00, 0x00,
	0x01, 0x07, 0x01, 0x60, 0x02, 0x7f, 0x7f, 0x01, 0x7f,
	0x03, 0x02, 0x01, 0x00,
	0x05, 0x03, 0x01, 0x00, 0x01,
	0x07, 0x07, 0x01, 0x03, 0x61, 0x64, 0x64, 0x00, 0x00,
	0x0a, 0x09, 0x01, 0x07, 0x00, 0x20, 0x00, 0x20, 0x01, 0x6a, 0x0b,
}

// oobTrapWasm:
//
//	(module
//	  (memory 1)
//	  (func (export "load_at") (param i32) (result i32)
//	    local.get 0
//	    i32.load))
//
// With offset 0 it returns 0; with offset 0x100000 (1 MiB > 1 page) it faults
// on WasmEdge's PROT_NONE linear-memory guard page inside AOT machine code.
var faultE2EOOBTrapWasm = []byte{
	0x00, 0x61, 0x73, 0x6d, 0x01, 0x00, 0x00, 0x00,
	0x01, 0x06, 0x01, 0x60, 0x01, 0x7f, 0x01, 0x7f,
	0x03, 0x02, 0x01, 0x00,
	0x05, 0x03, 0x01, 0x00, 0x01,
	0x07, 0x0b, 0x01, 0x07, 0x6c, 0x6f, 0x61, 0x64, 0x5f, 0x61, 0x74, 0x00, 0x00,
	0x0a, 0x09, 0x01, 0x07, 0x00, 0x20, 0x00, 0x28, 0x02, 0x00, 0x0b,
}

// hostCallWasm:
//
//	(module
//	  (import "env" "cb" (func $cb))
//	  (func (export "go") call $cb))
var faultE2EHostCallWasm = []byte{
	0x00, 0x61, 0x73, 0x6d, 0x01, 0x00, 0x00, 0x00,
	0x01, 0x04, 0x01, 0x60, 0x00, 0x00,
	0x02, 0x0a, 0x01, 0x03, 0x65, 0x6e, 0x76, 0x02, 0x63, 0x62, 0x00, 0x00,
	0x03, 0x02, 0x01, 0x00,
	0x07, 0x06, 0x01, 0x02, 0x67, 0x6f, 0x00, 0x01,
	0x0a, 0x06, 0x01, 0x04, 0x00, 0x10, 0x00, 0x0b,
}

// TestFaultAOTConcurrentLoadDeleteAndOOBTrapE2E exercises stack #1568:
// many concurrent WasmEdge AOT module loads (__register_frame) and VM deletes
// (__deregister_frame), nested AOT->hostcall->load/delete lifecycles, and
// concurrent hardware OOB memory traps inside AOT code. With patch 10
// (series 11), traps verify the faulting PC is in a loaded AOT code section
// and record the faulting PC without acquiring unwinder locks; zero deadlocks
// or hangs occur and Go's signal/recover handling stays intact afterwards.
func TestFaultAOTConcurrentLoadDeleteAndOOBTrapE2E(t *testing.T) {
	if err := EnsureGoSignalHandling(); err != nil {
		t.Fatalf("EnsureGoSignalHandling: %v", err)
	}
	if got := PatchSeries(); got < RequiredPatchSeries {
		t.Fatalf("PatchSeries = %d, want >= %d", got, RequiredPatchSeries)
	}
	if !GoFaultHandlerInstalled() {
		t.Fatalf("Go fault handler not installed after EnsureGoSignalHandling")
	}

	// Native Go/C addresses and 0 must never be classified as loaded AOT code.
	if IsAOTCodePC(0) {
		t.Fatalf("IsAOTCodePC(0) = true, want false")
	}
	nativePC := reflect.ValueOf(EnsureGoSignalHandling).Pointer()
	if IsAOTCodePC(nativePC) {
		t.Fatalf("IsAOTCodePC(native %#x) = true, want false", nativePC)
	}

	addAOT, err := compileAOTBytes(faultE2EAddWasm)
	if err != nil {
		t.Fatalf("compile add AOT: %v", err)
	}
	oobAOT, err := compileAOTBytes(faultE2EOOBTrapWasm)
	if err != nil {
		t.Fatalf("compile oob AOT: %v", err)
	}
	hostAOT, err := compileAOTBytes(faultE2EHostCallWasm)
	if err != nil {
		t.Fatalf("compile hostcall AOT: %v", err)
	}

	const (
		loaderWorkers   = 8
		loaderIters     = 40
		trapperWorkers  = 4
		trapperIters    = 60
		nestedWorkers   = 2
		nestedIters     = 25
		overallDeadline = 45 * time.Second
	)

	var (
		wg         sync.WaitGroup
		loadCycles atomic.Int64
		oobTraps   atomic.Int64
		errCh      = make(chan error, 32)
	)
	recordErr := func(err error) {
		select {
		case errCh <- err:
		default:
		}
	}

	runOneLoadDelete := func() error {
		vm := wasmedge.NewVM()
		if vm == nil {
			return fmt.Errorf("NewVM returned nil")
		}
		defer vm.Release()
		if err := vm.LoadWasmBuffer(addAOT); err != nil {
			return fmt.Errorf("LoadWasmBuffer: %w", err)
		}
		if err := vm.Validate(); err != nil {
			return fmt.Errorf("Validate: %w", err)
		}
		if err := vm.Instantiate(); err != nil {
			return fmt.Errorf("Instantiate: %w", err)
		}
		res, err := vm.Execute("add", int32(19), int32(23))
		if err != nil {
			return fmt.Errorf("Execute add: %w", err)
		}
		if len(res) != 1 || ToInt32(res[0]) != 42 {
			return fmt.Errorf("add(19, 23) = %v, want 42", res)
		}
		loadCycles.Add(1)
		return nil
	}

	// 1. Concurrent AOT module loads and VM deletes hammering __register_frame
	//    and __deregister_frame.
	for w := 0; w < loaderWorkers; w++ {
		wg.Add(1)
		go func(id int) {
			defer wg.Done()
			for i := 0; i < loaderIters; i++ {
				if err := runOneLoadDelete(); err != nil {
					recordErr(fmt.Errorf("loader %d iter %d: %w", id, i, err))
					return
				}
			}
		}(w)
	}

	// 2. Concurrent AOT hardware OOB memory traps (real SIGSEGV/SIGBUS in AOT).
	for w := 0; w < trapperWorkers; w++ {
		wg.Add(1)
		go func(id int) {
			defer wg.Done()
			vm := wasmedge.NewVM()
			if vm == nil {
				recordErr(fmt.Errorf("trapper %d: NewVM nil", id))
				return
			}
			defer vm.Release()
			if err := vm.LoadWasmBuffer(oobAOT); err != nil {
				recordErr(fmt.Errorf("trapper %d LoadWasmBuffer: %w", id, err))
				return
			}
			if err := vm.Validate(); err != nil {
				recordErr(fmt.Errorf("trapper %d Validate: %w", id, err))
				return
			}
			if err := vm.Instantiate(); err != nil {
				recordErr(fmt.Errorf("trapper %d Instantiate: %w", id, err))
				return
			}
			for i := 0; i < trapperIters; i++ {
				if _, err := vm.Execute("load_at", int32(0x100000)); err == nil {
					recordErr(fmt.Errorf("trapper %d iter %d: OOB load succeeded unexpectedly", id, i))
					return
				}
				oobTraps.Add(1)
				res, err := vm.Execute("load_at", int32(0))
				if err != nil {
					recordErr(fmt.Errorf("trapper %d iter %d: in-bounds load after trap failed: %w", id, i, err))
					return
				}
				if len(res) != 1 || ToInt32(res[0]) != 0 {
					recordErr(fmt.Errorf("trapper %d iter %d: in-bounds load = %v, want 0", id, i, res))
					return
				}
			}
		}(w)
	}

	// 3. Nested AOT -> hostcall -> load/delete AOT VM while a Fault guard is
	//    live on the calling OS thread (the #1568 builder flow shape).
	for w := 0; w < nestedWorkers; w++ {
		wg.Add(1)
		go func(id int) {
			defer wg.Done()
			runtime.LockOSThread()
			defer runtime.UnlockOSThread()
			vm := wasmedge.NewVM()
			if vm == nil {
				recordErr(fmt.Errorf("nested %d: NewVM nil", id))
				return
			}
			defer vm.Release()
			host := wasmedge.NewModule("env")
			if host == nil {
				recordErr(fmt.Errorf("nested %d: NewModule nil", id))
				return
			}
			var cbErr error
			ft := wasmedge.NewFunctionType(nil, nil)
			fn := wasmedge.NewFunction(ft, func(_ interface{}, _ *wasmedge.CallingFrame, _ []interface{}) ([]interface{}, wasmedge.Result) {
				if err := runOneLoadDelete(); err != nil {
					cbErr = err
					return nil, wasmedge.Result_Fail
				}
				return nil, wasmedge.Result_Success
			}, nil, 0)
			ft.Release()
			host.AddFunction("cb", fn)
			if err := vm.RegisterModule(host); err != nil {
				host.Release()
				recordErr(fmt.Errorf("nested %d RegisterModule: %w", id, err))
				return
			}
			if err := vm.LoadWasmBuffer(hostAOT); err != nil {
				recordErr(fmt.Errorf("nested %d LoadWasmBuffer: %w", id, err))
				return
			}
			if err := vm.Validate(); err != nil {
				recordErr(fmt.Errorf("nested %d Validate: %w", id, err))
				return
			}
			if err := vm.Instantiate(); err != nil {
				recordErr(fmt.Errorf("nested %d Instantiate: %w", id, err))
				return
			}
			for i := 0; i < nestedIters; i++ {
				if _, err := vm.Execute("go"); err != nil {
					recordErr(fmt.Errorf("nested %d iter %d: %w (cb=%v)", id, i, err, cbErr))
					return
				}
			}
		}(w)
	}

	done := make(chan struct{})
	go func() {
		wg.Wait()
		close(done)
	}()
	select {
	case <-done:
	case <-time.After(overallDeadline):
		t.Fatalf("DEADLOCK/HANG after %s (completed loads=%d traps=%d)", overallDeadline, loadCycles.Load(), oobTraps.Load())
	}

	close(errCh)
	for err := range errCh {
		t.Fatal(err)
	}

	wantLoads := int64(loaderWorkers*loaderIters + nestedWorkers*nestedIters)
	wantTraps := int64(trapperWorkers * trapperIters)
	if loadCycles.Load() != wantLoads {
		t.Fatalf("loadCycles = %d, want %d", loadCycles.Load(), wantLoads)
	}
	if oobTraps.Load() != wantTraps {
		t.Fatalf("oobTraps = %d, want %d", oobTraps.Load(), wantTraps)
	}
	if !GoFaultHandlerInstalled() {
		t.Fatalf("Go fault handler lost after concurrent AOT traps")
	}

	// Verify Go's own nil-deref panic/recover still works cleanly after traps.
	recovered := func() (ok bool) {
		defer func() {
			if recover() != nil {
				ok = true
			}
		}()
		var p *int
		*p = 1
		return false
	}()
	if !recovered {
		t.Fatalf("Go nil dereference was not recovered after concurrent AOT traps")
	}
	t.Logf("PASS: %d concurrent AOT load/delete cycles + %d hardware AOT OOB traps, 0 hangs, patch-series=%d",
		loadCycles.Load(), oobTraps.Load(), PatchSeries())
}

// TestFaultInSharedLibraryNotLongjmpedFromActiveAOTGuardE2E proves the exact
// #1568 guard in BOTH modes:
//   - pinned (signals.go): a fault inside libc on a thread holding an active
//     WasmEdge Fault guard is NOT redirected into WasmEdge _longjmp; the child
//     terminates cleanly by fatal signal with a diagnostic naming the PC.
//   - unpinned (direct WasmEdge lib/system/fault.cpp handler): WasmEdge's own
//     signalHandler verifies Fault::isAOTCodePC(pc), refuses to _longjmp out of
//     libc, and chains to the previous handler so the child terminates instead
//     of returning a Wasm trap error.
func TestFaultInSharedLibraryNotLongjmpedFromActiveAOTGuardE2E(t *testing.T) {
	if mode := os.Getenv("SDN_FAULT_SHLIB_CHILD"); mode != "" {
		if mode == "unpinned" {
			signalPinDisabled = true
		} else {
			if err := EnsureGoSignalHandling(); err != nil {
				fmt.Fprintf(os.Stderr, "EnsureGoSignalHandling: %v\n", err)
				os.Exit(2)
			}
		}
		hostAOT, err := compileAOTBytes(faultE2EHostCallWasm)
		if err != nil {
			fmt.Fprintf(os.Stderr, "compileAOTBytes: %v\n", err)
			os.Exit(2)
		}
		if mode == "unpinned" {
			// Verify WasmEdge's direct signalHandler still converts a real AOT
			// hardware OOB fault into a clean Wasm trap before proving it
			// refuses to _longjmp out of a shared-library fault.
			oobAOT, err := compileAOTBytes(faultE2EOOBTrapWasm)
			if err != nil {
				fmt.Fprintf(os.Stderr, "compileAOTBytes(oob): %v\n", err)
				os.Exit(2)
			}
			oobVM := wasmedge.NewVM()
			if oobVM == nil || oobVM.LoadWasmBuffer(oobAOT) != nil || oobVM.Validate() != nil || oobVM.Instantiate() != nil {
				fmt.Fprintf(os.Stderr, "setup oobVM failed\n")
				os.Exit(2)
			}
			if _, err := oobVM.Execute("load_at", int32(0x100000)); err == nil {
				fmt.Fprintf(os.Stderr, "unpinned AOT OOB load succeeded unexpectedly\n")
				os.Exit(2)
			}
			oobVM.Release()
		}
		runtime.LockOSThread()
		defer runtime.UnlockOSThread()
		vm := wasmedge.NewVM()
		if vm == nil {
			os.Exit(2)
		}
		defer vm.Release()
		host := wasmedge.NewModule("env")
		ft := wasmedge.NewFunctionType(nil, nil)
		fn := wasmedge.NewFunction(ft, func(_ interface{}, _ *wasmedge.CallingFrame, _ []interface{}) ([]interface{}, wasmedge.Result) {
			crashInLibcOnCurrentThread()
			return nil, wasmedge.Result_Success
		}, nil, 0)
		ft.Release()
		host.AddFunction("cb", fn)
		if err := vm.RegisterModule(host); err != nil {
			fmt.Fprintf(os.Stderr, "RegisterModule: %v\n", err)
			os.Exit(2)
		}
		if err := vm.LoadWasmBuffer(hostAOT); err != nil {
			fmt.Fprintf(os.Stderr, "LoadWasmBuffer: %v\n", err)
			os.Exit(2)
		}
		if err := vm.Validate(); err != nil {
			fmt.Fprintf(os.Stderr, "Validate: %v\n", err)
			os.Exit(2)
		}
		if err := vm.Instantiate(); err != nil {
			fmt.Fprintf(os.Stderr, "Instantiate: %v\n", err)
			os.Exit(2)
		}
		_, err = vm.Execute("go")
		// Reaching here means the shared-library fault was illegally turned
		// into a Wasm trap via _longjmp!
		fmt.Fprintf(os.Stderr, "BUG: shared-library fault returned as Wasm error: %v\n", err)
		os.Exit(42)
	}

	exe, err := os.Executable()
	if err != nil {
		t.Fatal(err)
	}
	for _, mode := range []string{"pinned", "unpinned"} {
		t.Run(mode, func(t *testing.T) {
			cmd := exec.Command(exe, "-test.run=^TestFaultInSharedLibraryNotLongjmpedFromActiveAOTGuardE2E$")
			cmd.Env = append(os.Environ(), "SDN_FAULT_SHLIB_CHILD="+mode, "GOTRACEBACK=none")
			var out bytes.Buffer
			cmd.Stdout = &out
			cmd.Stderr = &out
			err := cmd.Run()
			if err == nil {
				t.Fatalf("child exited 0 unexpectedly (mode=%s):\n%s", mode, out.String())
			}
			if exitErr, ok := err.(*exec.ExitError); ok && exitErr.ExitCode() == 42 {
				t.Fatalf("REGRESSION (#1568): shared-library fault inside active AOT guard _longjmp'd into a Wasm trap (mode=%s):\n%s", mode, out.String())
			}
			if exitErr, ok := err.(*exec.ExitError); ok && exitErr.ExitCode() == 2 {
				t.Fatalf("child setup failed (mode=%s):\n%s", mode, out.String())
			}
			if mode == "pinned" && !strings.Contains(out.String(), "outside loaded WasmEdge AOT code") {
				t.Fatalf("pinned child did not emit AOT-range refusal note:\n%s", out.String())
			}
			t.Logf("PASS (%s): child terminated cleanly (%v) without _longjmping out of shared library", mode, err)
		})
	}
}
