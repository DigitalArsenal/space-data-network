package modulert

import (
	"errors"
	"testing"

	"github.com/spacedatanetwork/sdn-server/internal/wasmrt"
)

// The license catalog also delivers what only browsers run. On host-01 every
// start logged fourteen "module poisoned" errors (calls for a manifest the
// module lacks) and thirty-seven failed loads (shader bundles that are not
// WASM, browser imports, code the runtime refuses), stack #2808.

var manifestExports = []string{"plugin_get_manifest_flatbuffer_size", "plugin_get_manifest_flatbuffer"}

func uleb(v int) []byte {
	var out []byte
	for {
		b := byte(v & 0x7f)
		v >>= 7
		if v == 0 {
			return append(out, b)
		}
		out = append(out, b|0x80)
	}
}

func wasmName(s string) []byte { return append(uleb(len(s)), s...) }

func wasmSection(id byte, body []byte) []byte {
	return append(append([]byte{id}, uleb(len(body))...), body...)
}

func wasmBinary(sections ...[]byte) []byte {
	out := []byte{0x00, 0x61, 0x73, 0x6d, 0x01, 0x00, 0x00, 0x00}
	for _, s := range sections {
		out = append(out, s...)
	}
	return out
}

// testModule is a module of functions () -> i32, imported from "env" under
// imports and exported under exports. Each exported function runs body, by
// default "return 7".
func testModule(imports, exports []string, body []byte) []byte {
	if body == nil {
		body = []byte{0x00, 0x41, 0x07, 0x0b} // no locals; i32.const 7; end
	}
	types := wasmSection(1, []byte{0x01, 0x60, 0x00, 0x01, 0x7f})
	importBody := uleb(len(imports))
	for _, name := range imports {
		importBody = append(importBody, wasmName("env")...)
		importBody = append(importBody, wasmName(name)...)
		importBody = append(importBody, 0x00, 0x00) // a function of type 0
	}
	functions, exportBody, code := uleb(len(exports)), uleb(len(exports)), uleb(len(exports))
	for i, name := range exports {
		functions = append(functions, 0x00)
		exportBody = append(exportBody, wasmName(name)...)
		exportBody = append(exportBody, 0x00)
		exportBody = append(exportBody, uleb(len(imports)+i)...)
		code = append(code, uleb(len(body))...)
		code = append(code, body...)
	}
	sections := [][]byte{types}
	if len(imports) > 0 {
		sections = append(sections, wasmSection(2, importBody))
	}
	return wasmBinary(append(sections, wasmSection(3, functions), wasmSection(7, exportBody), wasmSection(10, code))...)
}

func TestNonPluginReasonReadsOnlyTheHeaderAndExports(t *testing.T) {
	plugin := testModule(nil, manifestExports, nil)
	exportsOnly := wasmSection(7, append(append(uleb(1), wasmName("render")...), 0x00, 0x00))
	cases := []struct {
		name string
		wasm []byte
		want string
	}{
		{"a shader bundle", []byte("#version 300 es\nprecision highp float;\nvoid main() {}\n"), "not a WASM module"},
		{"empty bytes", nil, "not a WASM module"},
		{"a plugin", plugin, ""},
		{"a plugin with a custom section first", wasmBinary(wasmSection(0, wasmName("producers")), plugin[8:]), ""},
		{"a plugin with a signature trailer", append(append([]byte{}, plugin...), "SDNSIG\x01\xff\xff\xff\xff\x0f trailer"...), ""},
		{"a browser module", testModule([]string{"webgl_draw"}, []string{"render"}, nil), "exports no plugin manifest"},
		{"half the manifest", testModule(nil, manifestExports[:1], nil), "exports no plugin manifest"},
		{"code the runtime refuses", testModule(nil, []string{"draw"}, []byte{0x00, 0xff, 0x0b}), "exports no plugin manifest"},
		{"no export section", wasmBinary(wasmSection(1, []byte{0x00})), "exports no plugin manifest"},
		{"a truncated export section", wasmBinary(exportsOnly[:len(exportsOnly)-3]), ""},
		{"a component", []byte{0x00, 0x61, 0x73, 0x6d, 0x0d, 0x00, 0x01, 0x00, 0x07, 0x01, 0x00}, ""},
	}
	for _, tc := range cases {
		if got := NonPluginReason(tc.wasm); got != tc.want {
			t.Errorf("%s: NonPluginReason = %q, want %q", tc.name, got, tc.want)
		}
	}

	// The refused code is what host-01's com.orbpro.fastest-path hit: the
	// runtime cannot load it, and the export section still answers.
	if vm, err := wasmrt.NewModule(testModule(nil, []string{"draw"}, []byte{0x00, 0xff, 0x0b})); err == nil {
		vm.Release()
		t.Fatal("expected the runtime to refuse the module with an illegal opcode")
	}
}

func TestReadManifestLeavesAModuleWithoutAManifestUsable(t *testing.T) {
	load := func() *wasmrt.Module {
		t.Helper()
		vm, err := wasmrt.NewModule(testModule(nil, []string{"render"}, nil),
			wasmrt.WithMaxMemoryPages(4), wasmrt.WithExecTimeout(defaultInvokeTimeout))
		if err != nil {
			t.Fatal(err)
		}
		t.Cleanup(vm.Release)
		return vm
	}

	vm := load()
	if _, err := ReadManifest(vm); !errors.Is(err, ErrNoManifest) {
		t.Fatalf("ReadManifest = %v, want ErrNoManifest", err)
	}
	if vm.Poisoned() {
		t.Fatalf("ReadManifest poisoned the instance: %v", vm.PoisonCause())
	}
	result, err := vm.Execute("render")
	if err != nil || wasmrt.ToInt32(result[0]) != 7 {
		t.Fatalf("render after ReadManifest = %v, %v; want 7", result, err)
	}

	// Without the check, the call for the missing export is the trap that
	// poisons the instance.
	direct := load()
	if _, err := direct.Execute("plugin_get_manifest_flatbuffer_size"); err == nil {
		t.Fatal("expected calling a missing export to fail")
	}
	if !direct.Poisoned() {
		t.Fatal("expected calling a missing export to poison the instance")
	}
}
